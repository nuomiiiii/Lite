package metricstore

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/pkg/metric"
)

func evalSymlinksClosest(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func forbiddenSQLiteTargets(workingDir, realDataDir string) []string {
	candidates := []string{
		filepath.Join(realDataDir, "lite.db"),
		filepath.Join(realDataDir, "lite-instance.key"),
	}
	if mainRaw := strings.TrimSpace(flags.DatabaseFile); mainRaw != "" && !metric.IsMemoryDSN(mainRaw) {
		if mainPath := metric.SQLiteFilePath(mainRaw); mainPath != "" && mainPath != ":memory:" {
			if !filepath.IsAbs(mainPath) {
				mainPath = filepath.Join(workingDir, mainPath)
			}
			if resolvedMain, err := evalSymlinksClosest(mainPath); err == nil {
				candidates = append(candidates, resolvedMain)
			}
		}
	}
	out := make([]string, 0, len(candidates)*5)
	for _, base := range candidates {
		base = filepath.Clean(base)
		out = append(out, base)
		if !strings.EqualFold(filepath.Base(base), "lite-instance.key") {
			out = append(out, base+"-wal", base+"-shm", base+"-journal", base+".restore")
		}
	}
	return out
}

// ValidateMetricDBDSN validates a user-supplied writable target metrics
// database DSN across SQLite, MySQL, and PostgreSQL entry points.
func ValidateMetricDBDSN(driver, dsn string) error {
	return validateMetricDBDSN(driver, dsn, false)
}

// ValidateSourceMetricDBDSN validates a user-supplied source metrics database
// DSN for store-to-store migrations, permitting read-only SQLite URI modes.
func ValidateSourceMetricDBDSN(driver, dsn string) error {
	return validateMetricDBDSN(driver, dsn, true)
}

func validateMetricDBDSN(driver, dsn string, allowReadOnly bool) error {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil
	}
	resolved := ResolveDriverFromConfig(driver, dsn)
	switch resolved {
	case metric.DriverMySQL:
		decoded := dsn
		for i := 0; i < 5; i++ {
			if strings.Contains(strings.ToLower(decoded), "allowallfiles") {
				return errors.New("allowAllFiles is not permitted in metric_db_dsn")
			}
			next, err := url.QueryUnescape(decoded)
			if err != nil || next == decoded {
				break
			}
			decoded = next
		}
		if strings.Contains(strings.ToLower(decoded), "allowallfiles") {
			return errors.New("allowAllFiles is not permitted in metric_db_dsn")
		}
		_, err := metric.SanitizeMySQLDSN(dsn)
		return err
	case metric.DriverPostgreSQL:
		_, err := metric.SanitizePostgreSQLDSN(dsn)
		return err
	case metric.DriverSQLite:
		return validateSQLiteMetricDBDSN(dsn, allowReadOnly)
	default:
		return errors.New("unsupported metric database driver")
	}
}

func validateSQLiteMetricDBDSN(dsn string, allowReadOnly bool) error {
	for i := 0; i < len(dsn); i++ {
		if dsn[i] < 0x20 || dsn[i] == 0x7f {
			return errors.New("invalid SQLite path")
		}
	}
	if strings.ContainsRune(dsn, '#') {
		return errors.New("URI fragment '#' is not permitted in SQLite metric_db_dsn")
	}
	if strings.ContainsRune(dsn, '%') {
		return errors.New("percent-encoding is not permitted in SQLite metric_db_dsn")
	}
	if len(dsn) >= 5 && strings.EqualFold(dsn[:5], "file:") && !strings.HasPrefix(dsn, "file:") {
		return errors.New("SQLite file: URI scheme must be lowercase")
	}
	if strings.HasPrefix(dsn, "file://") {
		return errors.New("URI authority is not permitted in SQLite metric_db_dsn")
	}
	if metric.IsMemoryDSN(dsn) {
		return errors.New("SQLite metric_db_dsn must point to a file inside ./data/")
	}
	if _, rawQuery, hasQuery := strings.Cut(dsn, "?"); hasQuery {
		values, err := url.ParseQuery(rawQuery)
		if err != nil {
			return errors.New("invalid query parameters in SQLite metric_db_dsn")
		}
		for key, vals := range values {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			switch lowerKey {
			case "mode":
				for _, rawVal := range vals {
					mode := strings.ToLower(strings.TrimSpace(rawVal))
					if mode == "memory" {
						return errors.New("SQLite metric_db_dsn must point to a file inside ./data/")
					}
					if allowReadOnly {
						if mode != "ro" && mode != "rw" && mode != "rwc" {
							return errors.New("unsupported SQLite mode in metric_db_dsn")
						}
					} else if mode != "rw" && mode != "rwc" {
						return errors.New("SQLite metric_db_dsn must use a writable mode")
					}
				}
			case "immutable":
				if !allowReadOnly {
					for _, rawVal := range vals {
						v := strings.ToLower(strings.TrimSpace(rawVal))
						if v != "0" && v != "false" && v != "no" && v != "off" {
							return errors.New("immutable SQLite database is not permitted as metric_db_dsn")
						}
					}
				}
			case "_query_only", "query_only":
				if !allowReadOnly {
					for _, rawVal := range vals {
						v := strings.ToLower(strings.TrimSpace(rawVal))
						if v != "0" && v != "false" && v != "no" && v != "off" {
							return errors.New("query_only SQLite database is not permitted as metric_db_dsn")
						}
					}
				}
			}
		}
	}
	dbPath := metric.SQLiteFilePath(dsn)
	if dbPath == "" || dbPath == ":memory:" {
		return errors.New("SQLite metric_db_dsn must point to a file inside ./data/")
	}
	if strings.HasPrefix(dbPath, `\\`) ||
		strings.HasPrefix(dbPath, `//`) ||
		strings.HasPrefix(dbPath, `/\`) ||
		strings.HasPrefix(dbPath, `\/`) {
		return errors.New("UNC or network share paths are not permitted in SQLite metric_db_dsn")
	}
	if strings.Contains(dbPath, "..") {
		return errors.New("SQLite path cannot contain '..'")
	}
	workingDir, err := os.Getwd()
	if err != nil {
		return errors.New("failed to determine working directory")
	}
	if vol := filepath.VolumeName(dbPath); vol != "" {
		if !strings.EqualFold(vol, filepath.VolumeName(workingDir)) || !filepath.IsAbs(dbPath) {
			return errors.New("SQLite metric_db_dsn must reside on the same volume inside ./data/")
		}
	}
	if (strings.HasPrefix(dbPath, "/") || strings.HasPrefix(dbPath, `\`)) && !filepath.IsAbs(dbPath) {
		return errors.New("SQLite metric_db_dsn must reside inside ./data/")
	}
	dataDir, err := evalSymlinksClosest(filepath.Join(workingDir, "data"))
	if err != nil {
		return errors.New("failed to resolve data directory")
	}
	absTarget, err := evalSymlinksClosest(dbPath)
	if err != nil {
		return errors.New("invalid SQLite path")
	}
	rel, err := filepath.Rel(dataDir, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("SQLite metric_db_dsn must reside inside ./data/")
	}
	baseLower := strings.ToLower(filepath.Base(absTarget))
	if baseLower == "lite-instance.key" {
		return errors.New("SQLite metric_db_dsn cannot target reserved system files")
	}
	for _, forbidden := range forbiddenSQLiteTargets(workingDir, dataDir) {
		if strings.EqualFold(absTarget, forbidden) {
			return errors.New("SQLite metric_db_dsn cannot target the main database or reserved files")
		}
	}
	return nil
}
