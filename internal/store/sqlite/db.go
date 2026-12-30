package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite3 "modernc.org/sqlite"
)

func init() {
	sqlite3.MustRegisterDeterministicScalarFunction(
		"pinyin_sort_key",
		1,
		func(_ *sqlite3.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) == 0 || args[0] == nil {
				return "", nil
			}
			switch v := args[0].(type) {
			case string:
				return PinyinSortKey(v), nil
			case []byte:
				return PinyinSortKey(string(v)), nil
			default:
				return PinyinSortKey(fmt.Sprint(v)), nil
			}
		},
	)
	sqlite3.MustRegisterDeterministicScalarFunction(
		"parental_rating_rank",
		1,
		func(_ *sqlite3.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) == 0 || args[0] == nil {
				return int64(0), nil
			}
			switch v := args[0].(type) {
			case string:
				return int64(ParseParentalRatingValue(v)), nil
			case []byte:
				return int64(ParseParentalRatingValue(string(v))), nil
			default:
				return int64(ParseParentalRatingValue(fmt.Sprint(v))), nil
			}
		},
	)
}

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store manages separated read/write SQLite pools configured with WAL mode.
type Store struct {
	Writer *sql.DB
	Reader *sql.DB

	activityHookMu       sync.RWMutex
	onActivityLogCreated func(ActivityLogRecord)
}

// SetOnActivityLogCreated registers an optional callback invoked after a new ActivityLogRecord
// is inserted into SQLite so callers can publish EventActivityLogCreated without coupling sqlite to eventbus.
func (s *Store) SetOnActivityLogCreated(fn func(ActivityLogRecord)) {
	if s == nil {
		return
	}
	s.activityHookMu.Lock()
	s.onActivityLogCreated = fn
	s.activityHookMu.Unlock()
}

func (s *Store) notifyActivityLogCreated(entry ActivityLogRecord) {
	if s == nil {
		return
	}
	s.activityHookMu.RLock()
	fn := s.onActivityLogCreated
	s.activityHookMu.RUnlock()
	if fn != nil {
		fn(entry)
	}
}

func envIntWithDefault(key string, defVal, minVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defVal
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defVal
	}
	if v < minVal {
		return minVal
	}
	return v
}

func escapeSQLiteURIPath(p string) string {
	p = strings.ReplaceAll(p, `\`, `/`)
	return strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(p)
}

func Open(dbPath string) (*Store, error) {
	cacheMB := envIntWithDefault("AMBRA_SQLITE_CACHE_MB", 64, 4)
	mmapMB := envIntWithDefault("AMBRA_SQLITE_MMAP_MB", 256, 0)
	cacheKB := cacheMB * 1024
	mmapBytes := int64(mmapMB) * 1024 * 1024
	escapedPath := escapeSQLiteURIPath(dbPath)

	writerDSN := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-%d)",
		escapedPath, cacheKB,
	)

	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	readerDSN := fmt.Sprintf(
		"file:%s?mode=ro&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-%d)",
		escapedPath, cacheKB,
	)
	if mmapBytes > 0 {
		readerDSN += fmt.Sprintf("&_pragma=mmap_size(%d)", mmapBytes)
	}
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	maxReaders := runtime.NumCPU() * 2
	if maxReaders < 4 {
		maxReaders = 4
	}
	reader.SetMaxOpenConns(maxReaders)
	reader.SetMaxIdleConns(maxReaders)

	s := &Store{Writer: writer, Reader: reader}
	if err := s.migrate(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	_, _ = s.Writer.ExecContext(context.Background(), `PRAGMA optimize`)
	return s, nil
}

func (s *Store) Close() error {
	var firstErr error
	if s.Reader != nil {
		if err := s.Reader.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.Writer != nil {
		_, _ = s.Writer.Exec(`PRAGMA optimize`)
		if err := s.Writer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Store) migrate(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/001_init.sql")
	if err != nil {
		return fmt.Errorf("read migration 001: %w", err)
	}
	if _, err := s.Writer.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply migration 001: %w", err)
	}
	if _, err := s.Writer.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (1, ?)`,
		time.Now().Unix(),
	); err != nil {
		return err
	}

	var v2 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 2`).Scan(&v2); err != nil {
		return err
	}
	if v2 == 0 {
		// Rebuild item_images without foreign key on items(id) so people and taxonomies can also store images.
		var ddl string
		_ = s.Writer.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'table' AND name = 'item_images'`).Scan(&ddl)
		if ddl != "" && strings.Contains(strings.ToUpper(ddl), "REFERENCES") {
			tx, err := s.Writer.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			stmts := []string{
				`CREATE TABLE item_images_new (
					item_id     TEXT NOT NULL,
					image_type  TEXT NOT NULL,
					image_index INTEGER NOT NULL DEFAULT 0,
					path        TEXT NOT NULL,
					tag         TEXT NOT NULL,
					width       INTEGER,
					height      INTEGER,
					blurhash    TEXT,
					PRIMARY KEY (item_id, image_type, image_index)
				)`,
				`INSERT OR IGNORE INTO item_images_new (item_id, image_type, image_index, path, tag, width, height, blurhash)
				 SELECT item_id, image_type, image_index, path, tag, width, height, blurhash FROM item_images`,
				`DROP TABLE item_images`,
				`ALTER TABLE item_images_new RENAME TO item_images`,
			}
			for _, st := range stmts {
				if _, err := tx.ExecContext(ctx, st); err != nil {
					return fmt.Errorf("apply migration 002: %w", err)
				}
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		if _, err := s.Writer.ExecContext(ctx,
			`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (2, ?)`,
			time.Now().Unix(),
		); err != nil {
			return err
		}
	}

	var v3 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&v3); err != nil {
		return err
	}
	if v3 == 0 {
		if err := s.applyMigrationV3(ctx); err != nil {
			return err
		}
	}

	var v4 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4`).Scan(&v4); err != nil {
		return err
	}
	if v4 == 0 {
		if err := s.applyMigrationV4(ctx); err != nil {
			return err
		}
	}

	var v5 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 5`).Scan(&v5); err != nil {
		return err
	}
	if v5 == 0 {
		if err := s.applyMigrationV5(ctx); err != nil {
			return err
		}
	}
	var v6 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 6`).Scan(&v6); err != nil {
		return err
	}
	if v6 == 0 {
		tx, err := s.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		traktSQL, err := migrationsFS.ReadFile("migrations/006_user_trakt.sql")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(traktSQL)); err != nil {
			return fmt.Errorf("migration 006 user Trakt accounts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (6, ?)`, time.Now().Unix()); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	var v7 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 7`).Scan(&v7); err != nil {
		return err
	}
	if v7 == 0 {
		if err := s.applyMigrationV7(ctx); err != nil {
			return err
		}
	}

	var v8 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&v8); err != nil {
		return err
	}
	if v8 == 0 {
		tx, err := s.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		histSQL, err := migrationsFS.ReadFile("migrations/008_playback_history.sql")
		if err != nil {
			return fmt.Errorf("read migration 008: %w", err)
		}
		if _, err := tx.ExecContext(ctx, string(histSQL)); err != nil {
			return fmt.Errorf("migration 008 playback_history: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (8, ?)`, time.Now().Unix()); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	var v9 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 9`).Scan(&v9); err != nil {
		return err
	}
	if v9 == 0 {
		tx, err := s.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		reqSQL, err := migrationsFS.ReadFile("migrations/009_media_requests.sql")
		if err != nil {
			return fmt.Errorf("read migration 009: %w", err)
		}
		if _, err := tx.ExecContext(ctx, string(reqSQL)); err != nil {
			return fmt.Errorf("migration 009 media_requests: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (9, ?)`, time.Now().Unix()); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	var v10 int
	if err := s.Writer.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 10`).Scan(&v10); err != nil {
		return err
	}
	if v10 == 0 {
		tx, err := s.Writer.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		trackerSQL, err := migrationsFS.ReadFile("migrations/010_user_simkl_wetrakr.sql")
		if err != nil {
			return fmt.Errorf("read migration 010: %w", err)
		}
		if _, err := tx.ExecContext(ctx, string(trackerSQL)); err != nil {
			return fmt.Errorf("migration 010 user Simkl/WeTrakr accounts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (10, ?)`, time.Now().Unix()); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) tableColumns(ctx context.Context, table string) (map[string]bool, error) {
	cols := make(map[string]bool)
	rows, err := s.Writer.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

func (s *Store) applyMigrationV7(ctx context.Context) error {
	uidCols, err := s.tableColumns(ctx, "user_item_data")
	if err != nil {
		return fmt.Errorf("migration 007 user_item_data columns: %w", err)
	}
	keyCols, err := s.tableColumns(ctx, "api_keys")
	if err != nil {
		return fmt.Errorf("migration 007 api_keys columns: %w", err)
	}

	sqlBytes, err := migrationsFS.ReadFile("migrations/007_remediation.sql")
	if err != nil {
		return fmt.Errorf("read migration 007: %w", err)
	}

	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if !uidCols["likes"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_item_data ADD COLUMN likes INTEGER NULL`); err != nil {
			return fmt.Errorf("migration 007 add user_item_data.likes: %w", err)
		}
	}
	if !keyCols["key_id"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE api_keys ADD COLUMN key_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 007 add api_keys.key_id: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET key_id = lower(hex(randomblob(16))) WHERE COALESCE(key_id, '') = ''`); err != nil {
		return fmt.Errorf("migration 007 backfill api_keys.key_id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_api_keys_key_id ON api_keys(key_id)`); err != nil {
		return fmt.Errorf("migration 007 index api_keys.key_id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply migration 007 tables: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET parental_rating_value = parental_rating_rank(official_rating)`); err != nil {
		return fmt.Errorf("migration 007 refresh parental_rating_value: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (7, ?)`, time.Now().Unix()); err != nil {
		return fmt.Errorf("migration 007 record version: %w", err)
	}
	return tx.Commit()
}

func (s *Store) applyMigrationV3(ctx context.Context) error {
	cols := make(map[string]bool)
	rows, err := s.Writer.QueryContext(ctx, `PRAGMA table_info(items)`)
	if err != nil {
		return fmt.Errorf("migration 003 pragma table_info: %w", err)
	}
	for rows.Next() {
		var (
			cid        int
			name, ctyp string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctyp, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("migration 003 scan table_info: %w", err)
		}
		cols[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if !cols["sort_key"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE items ADD COLUMN sort_key TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 003 add sort_key: %w", err)
		}
	}
	if !cols["extra_type"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE items ADD COLUMN extra_type TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 003 add extra_type: %w", err)
		}
	}
	if !cols["parental_rating_value"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE items ADD COLUMN parental_rating_value INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("migration 003 add parental_rating_value: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE items
		SET sort_key = pinyin_sort_key(COALESCE(NULLIF(sort_name, ''), name)),
		    extra_type = LOWER(COALESCE(json_extract(extra_json, '$.extra_type'), '')),
		    parental_rating_value = parental_rating_rank(official_rating)
	`); err != nil {
		return fmt.Errorf("migration 003 backfill items: %w", err)
	}

	indexStmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_items_lib_type_sortkey ON items(library_id, type, sort_key) WHERE extra_type = ''`,
		`CREATE INDEX IF NOT EXISTS idx_items_type_sortkey ON items(type, sort_key) WHERE extra_type = ''`,
		`CREATE INDEX IF NOT EXISTS idx_items_lib_type_created ON items(library_id, type, date_created DESC) WHERE extra_type = ''`,
		`CREATE INDEX IF NOT EXISTS idx_items_parent_extras ON items(parent_id, extra_type) WHERE extra_type != ''`,
	}
	for _, st := range indexStmts {
		if _, err := tx.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("migration 003 create index: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (3, ?)`,
		time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("migration 003 record version: %w", err)
	}

	return tx.Commit()
}

func (s *Store) applyMigrationV4(ctx context.Context) error {
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	indexStmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_users_name_nocase ON users(LOWER(name))`,
		`CREATE INDEX IF NOT EXISTS idx_activity_logs_created_at ON activity_logs(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_item_collections_item_id ON item_collections(item_id)`,
	}
	for _, st := range indexStmts {
		if _, err := tx.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("migration 004 create index: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (4, ?)`,
		time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("migration 004 record version: %w", err)
	}

	return tx.Commit()
}

func (s *Store) applyMigrationV5(ctx context.Context) error {
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Safely deduplicate any pre-existing case-insensitive duplicate usernames before adding unique index.
	type userRow struct {
		rowid int64
		id    string
		name  string
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, id, name FROM users ORDER BY created_at ASC, rowid ASC`)
	if err != nil {
		return fmt.Errorf("migration 005 list users: %w", err)
	}
	var allUsers []userRow
	for rows.Next() {
		var u userRow
		if err := rows.Scan(&u.rowid, &u.id, &u.name); err != nil {
			rows.Close()
			return fmt.Errorf("migration 005 scan user: %w", err)
		}
		allUsers = append(allUsers, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("migration 005 iter users: %w", err)
	}
	rows.Close()

	reservedLower := make(map[string]struct{}, len(allUsers))
	for _, u := range allUsers {
		reservedLower[strings.ToLower(u.name)] = struct{}{}
	}
	seenLower := make(map[string]struct{}, len(allUsers))
	for _, u := range allUsers {
		low := strings.ToLower(u.name)
		if _, dup := seenLower[low]; !dup {
			seenLower[low] = struct{}{}
			continue
		}
		candidate := fmt.Sprintf("%s_dup_%d", u.name, u.rowid)
		for suffix := 1; ; suffix++ {
			if _, exists := reservedLower[strings.ToLower(candidate)]; !exists {
				break
			}
			candidate = fmt.Sprintf("%s_dup_%d_%d", u.name, u.rowid, suffix)
		}
		candLow := strings.ToLower(candidate)
		seenLower[candLow] = struct{}{}
		reservedLower[candLow] = struct{}{}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET name = ? WHERE id = ?`, candidate, u.id); err != nil {
			return fmt.Errorf("migration 005 rename duplicate user %s: %w", u.id, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_users_name_nocase`); err != nil {
		return fmt.Errorf("migration 005 drop old index: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_users_name_nocase_unique ON users(LOWER(name))`); err != nil {
		return fmt.Errorf("migration 005 create unique index: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (5, ?)`,
		time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("migration 005 record version: %w", err)
	}

	return tx.Commit()
}
