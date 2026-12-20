package ipserver

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
	"github.com/oschwald/maxminddb-golang/v2"
	_ "modernc.org/sqlite"
)

// geoName returns a localized value from a complete cached database row. City
// rows have no stable public identifier, so callers select them by English
// name.
func geoName(ctx context.Context, table, lang string, filters map[string]string) string {
	return geoRow(ctx, table, filters)[lang]
}

var geoRows = struct {
	sync.RWMutex
	rows map[string]map[string]string
}{rows: make(map[string]map[string]string)}

func validGeoIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func geoRow(ctx context.Context, table string, filters map[string]string) map[string]string {
	geoMu.RLock()
	db := geoDb
	if db == nil {
		geoMu.RUnlock()
		return nil
	}
	defer geoMu.RUnlock()

	if !validGeoIdentifier(table) {
		return nil
	}
	filterKeys := make([]string, 0, len(filters))
	for key := range filters {
		if !validGeoIdentifier(key) {
			return nil
		}
		filterKeys = append(filterKeys, key)
	}
	sort.Strings(filterKeys)
	cacheKey := table
	for _, key := range filterKeys {
		cacheKey += "\x00" + key + "=" + filters[key]
	}
	geoRows.RLock()
	if row, ok := geoRows.rows[cacheKey]; ok {
		geoRows.RUnlock()
		return row
	}
	geoRows.RUnlock()

	columns, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%q)", table))
	if err != nil {
		logger.WarnContext(ctx, "geo database schema lookup failed", "table", table, "err", err)
		return nil
	}
	known := map[string]bool{}
	for columns.Next() {
		var cid, notnull, pk int
		var name, typ string
		var defaultValue any
		if err := columns.Scan(&cid, &name, &typ, &notnull, &defaultValue, &pk); err != nil {
			_ = columns.Close()
			logger.WarnContext(ctx, "geo database schema read failed", "table", table, "err", err)
			return nil
		}
		known[name] = true
	}
	if err := columns.Err(); err != nil {
		_ = columns.Close()
		logger.WarnContext(ctx, "geo database schema read failed", "table", table, "err", err)
		return nil
	}
	_ = columns.Close()
	langs := make([]string, 0, len(Languages))
	for language := range Languages {
		if known[string(language)] {
			langs = append(langs, string(language))
		}
	}
	sort.Strings(langs)
	if len(langs) == 0 || len(filters) == 0 {
		return nil
	}
	where := make([]string, 0, len(filterKeys))
	args := make([]any, 0, len(filterKeys))
	for _, key := range filterKeys {
		value, ok := filters[key]
		if !ok {
			continue
		}
		if !known[key] {
			return nil
		}
		where = append(where, fmt.Sprintf("%q = ?", key))
		args = append(args, value)
	}
	if len(where) == 0 {
		return nil
	}
	selectedColumns := append([]string(nil), langs...)
	// Keep the region table's composite primary key in the cached projection
	// so an English-name lookup can recover the subdivision-code suffix.
	if known["region_code"] {
		selectedColumns = append(selectedColumns, "region_code")
	}
	selected := make([]string, len(selectedColumns))
	for i, column := range selectedColumns {
		selected[i] = fmt.Sprintf("%q", column)
	}
	query := fmt.Sprintf("SELECT %s FROM %q WHERE %s LIMIT 1", strings.Join(selected, ","), table, strings.Join(where, " AND "))
	values := make([]sql.NullString, len(selectedColumns))
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := db.QueryRowContext(ctx, query, args...).Scan(dest...); err != nil {
		if err != sql.ErrNoRows {
			logger.WarnContext(ctx, "geo name lookup failed", "table", table, "err", err)
		}
		return nil
	}
	row := make(map[string]string, len(selectedColumns))
	for i, column := range selectedColumns {
		if values[i].Valid {
			row[column] = values[i].String
		}
	}
	geoRows.Lock()
	if existing, ok := geoRows.rows[cacheKey]; ok {
		row = existing
	} else {
		geoRows.rows[cacheKey] = row
	}
	geoRows.Unlock()
	return row
}

// geoTables returns valid table names beginning with prefix in stable order.
// It is used when a geo table's subdivision suffix is more specific than the
// upstream's region code, while the lookup itself remains keyed by exact data.
func geoTables(ctx context.Context, prefix string) []string {
	geoMu.RLock()
	db := geoDb
	if db == nil {
		geoMu.RUnlock()
		return nil
	}
	defer geoMu.RUnlock()

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND substr(name, 1, ?) = ?`, len(prefix), prefix)
	if err != nil {
		logger.WarnContext(ctx, "geo database table listing failed", "prefix", prefix, "err", err)
		return nil
	}
	defer rows.Close()
	tables := make([]string, 0)
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			logger.WarnContext(ctx, "geo database table listing failed", "prefix", prefix, "err", err)
			return nil
		}
		if strings.HasPrefix(table, prefix) && validGeoIdentifier(table) {
			tables = append(tables, table)
		}
	}
	if err := rows.Err(); err != nil {
		logger.WarnContext(ctx, "geo database table listing failed", "prefix", prefix, "err", err)
		return nil
	}
	sort.Strings(tables)
	return tables
}

var (
	geoMu sync.RWMutex
	geoDb *sql.DB

	geoIPMu sync.RWMutex
	geoIPDb *maxminddb.Reader
)

// LoadGeo opens path as a read-only sqlite3 database.
func LoadGeo(path string) error {
	p := filepath.ToSlash(path)
	escapedPath := url.PathEscape(p)
	dsn := "file:" + escapedPath + "?mode=ro"

	logger.Debug("geo: load", "dns", dsn)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}

	// sql.Open is lazy; check that the file exists and is a usable database
	// before publishing it.
	if err := db.Ping(); err != nil {
		db.Close()
		return err
	}

	geoMu.Lock()
	old := geoDb
	geoDb = db
	geoMu.Unlock()
	geoRows.Lock()
	geoRows.rows = make(map[string]map[string]string)
	geoRows.Unlock()

	if old != nil {
		return old.Close()
	}

	logger.Debug("geo: loaded")
	return nil
}

func CloseGeo() error {
	geoMu.Lock()
	db := geoDb
	geoDb = nil
	geoMu.Unlock()
	geoRows.Lock()
	geoRows.rows = make(map[string]map[string]string)
	geoRows.Unlock()

	if db == nil {
		return nil
	}

	return db.Close()
}

func LoadGeoIP(path string) error {
	logger.Debug("geoip: load", "path", path)

	db, err := maxminddb.Open(path)
	if err != nil {
		return err
	}

	geoIPMu.Lock()
	old := geoIPDb
	geoIPDb = db
	geoIPMu.Unlock()

	if old != nil {
		return old.Close()
	}

	logger.Debug("geoip: loaded")
	return nil
}

func CloseGeoIP() error {
	geoIPMu.Lock()
	db := geoIPDb
	geoIPDb = nil
	geoIPMu.Unlock()

	if db == nil {
		return nil
	}

	return db.Close()
}

func GeoIPResolve(addr netip.Addr) upstream.ISOCode {
	if geoIPDb == nil {
		logger.Warn("geoip: requested before geoip loading")
		return ISOCODE_UNKNOWN
	}

	var isocode string
	if err := geoIPDb.Lookup(addr).Decode(&isocode); err != nil {
		logger.Warn("geoip: no such geoip", "addr", addr)
		return ISOCODE_UNKNOWN
	}

	if len(isocode) == 0 {
		return ISOCODE_UNKNOWN
	}

	return upstream.ISOCode(strings.ToUpper(isocode))
}
