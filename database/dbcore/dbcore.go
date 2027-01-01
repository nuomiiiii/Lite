package dbcore

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/nuomiiiii/lite/cmd/flags"
	"github.com/nuomiiiii/lite/database/billing"
	"github.com/nuomiiiii/lite/database/models"
	"github.com/nuomiiiii/lite/pkg/config"
	"github.com/nuomiiiii/lite/pkg/migrations"
	"github.com/nuomiiiii/lite/utils/instancekey"
	logger "github.com/nuomiiiii/lite/utils/log"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// zipDirectoryExcluding 将 srcDir 打包为 dstZip，exclude 是绝对路径集合需要排除。
// 实例密钥只以 zip 根目录 lite-instance.key 出现一次，内容来自当前实例密钥路径。
func isTransientDataSubdir(rel string) bool {
	top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
	return top == ".uploading" || top == ".mcp_transfers"
}

func zipDirectoryExcluding(srcDir, dstZip string, exclude map[string]struct{}) error {
	return zipDirectoryWithFiles(srcDir, dstZip, exclude, nil)
}

// zipDirectoryWithFiles substitutes snapshot entries without opening their live
// counterparts. Closing a plain file descriptor can drop SQLite's POSIX locks.
func zipDirectoryWithFiles(srcDir, dstZip string, exclude map[string]struct{}, extraFiles map[string]string) error {
	normExclude := make(map[string]struct{}, len(exclude))
	var excludedFiles []os.FileInfo
	for p := range exclude {
		abs, _ := filepath.Abs(p)
		normExclude[abs] = struct{}{}
		if info, err := os.Stat(abs); err == nil {
			excludedFiles = append(excludedFiles, info)
		}
	}

	tmpZip := dstZip + ".partial"
	_ = os.Remove(tmpZip)
	out, err := os.Create(tmpZip)
	if err != nil {
		return err
	}
	failed := true
	defer func() {
		out.Close()
		if failed {
			_ = os.Remove(tmpZip)
			_ = os.Remove(dstZip)
		}
	}()

	zw := zip.NewWriter(out)
	absSrc, _ := filepath.Abs(srcDir)
	walkErr := filepath.Walk(absSrc, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if _, ok := normExclude[path]; ok {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// A symlink/hardlink alias must not reopen an excluded live SQLite inode.
		identity := info
		if info.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Stat(path); err == nil {
				identity = target
			}
		}
		for _, excluded := range excludedFiles {
			if os.SameFile(identity, excluded) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		rel, err := filepath.Rel(absSrc, path)
		if err != nil {
			return err
		}
		if strings.EqualFold(filepath.Base(rel), instancekey.FileName) {
			return nil
		}
		if rel == "." {
			return nil
		}
		if info.IsDir() && isTransientDataSubdir(rel) {
			return filepath.SkipDir
		}
		zipName := filepath.ToSlash(rel)
		if _, replaced := extraFiles[zipName]; replaced {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() {
			_, err := zw.Create(zipName + "/")
			return err
		}
		return writeZipFile(zw, zipName, path)
	})
	if walkErr != nil {
		zw.Close()
		return walkErr
	}
	if err := writeExtraZipFiles(zw, extraFiles); err != nil {
		zw.Close()
		return err
	}
	encoded, err := instanceKeyForArchive(srcDir)
	if err != nil {
		zw.Close()
		return err
	}
	if encoded != "" {
		w, err := zw.Create(instancekey.FileName)
		if err != nil {
			zw.Close()
			return err
		}
		if _, err := w.Write([]byte(encoded)); err != nil {
			zw.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := replaceCompletedFile(tmpZip, dstZip); err != nil {
		return err
	}
	failed = false
	return nil
}

func replaceCompletedFile(tmp, dest string) error {
	if err := os.Rename(tmp, dest); err == nil {
		return nil
	} else if !shouldFallbackDirectoryMove(err) {
		return err
	}
	info, err := os.Stat(tmp)
	perm := os.FileMode(0o600)
	if err == nil {
		perm = info.Mode().Perm()
	}
	if err := copyFile(tmp, dest, perm); err != nil {
		return err
	}
	return os.Remove(tmp)
}

// removeAllInDirExcept 删除 dir 下除 exclude 指定绝对路径外的所有文件和文件夹

// unzipToDir 将 zipPath 解压到 dstDir，包含路径遍历保护
func unzipToDir(zipPath, dstDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	absDst, _ := filepath.Abs(dstDir)

	for _, f := range zr.File {
		// 构造目标路径并做路径遍历保护
		cleanName := filepath.Clean(f.Name)
		targetPath := filepath.Join(absDst, cleanName)
		if !strings.HasPrefix(targetPath, absDst+string(os.PathSeparator)) && targetPath != absDst {
			return fmt.Errorf("illegal file path in zip: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
			continue
		}
		if strings.EqualFold(filepath.Base(cleanName), "lite-instance.key") {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(targetPath)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}

func validateRestoredSQLite(path, label string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open restored %s: %w", label, err)
	}
	header := make([]byte, 16)
	_, headerErr := io.ReadFull(file, header)
	file.Close()
	if headerErr != nil {
		return fmt.Errorf("read restored %s header: %w", label, headerErr)
	}
	if string(header) != "SQLite format 3\x00" {
		return fmt.Errorf("restored %s is not a valid SQLite database", label)
	}
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		return fmt.Errorf("open restored %s: %w", label, err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("open restored %s: %w", label, err)
	}
	var check string
	if err := db.QueryRow(`PRAGMA quick_check(1)`).Scan(&check); err != nil {
		return fmt.Errorf("inspect restored %s: %w", label, err)
	}
	if check != "ok" {
		return fmt.Errorf("restored %s failed integrity check: %s", label, check)
	}
	return nil
}

func sqliteReadOnlyDSN(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return "file:" + filepath.ToSlash(abs) + "?mode=ro"
}

// restoreStagedBackup extracts and validates the entire archive before it
// replaces data/. Directory renames keep the previous data intact if the new
// package cannot be prepared or published.
type stagedRestore struct {
	dataDir         string
	previousDir     string
	stageDir        string
	preRestorePath  string
	pendingMarker   string
	committedMarker string
	previousKeyPath string
	finished        bool
	mu              sync.Mutex
}

const (
	restorePendingMarkerName   = ".lite-restore-pending.json"
	restoreCommittedMarkerName = ".lite-restore-committed"
	restoreStagePrefix         = ".lite-restore-"
	restorePreviousPrefix      = ".lite-restore-old-"
)

type restoreJournal struct {
	DataDir         string `json:"data_dir"`
	PreviousDir     string `json:"previous_dir"`
	StageDir        string `json:"stage_dir"`
	PreviousKeyFile string `json:"previous_key_file,omitempty"`
}

func restoreMarkerPaths(dataDir string) (string, string, string, error) {
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", "", "", fmt.Errorf("resolve restore data directory: %w", err)
	}
	parent := filepath.Dir(absDataDir)
	return absDataDir,
		filepath.Join(parent, restorePendingMarkerName),
		filepath.Join(parent, restoreCommittedMarkerName),
		nil
}

func writeRestoreMarker(path string, content []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".lite-restore-marker-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

func resolveRestoreJournalPath(parent, name string, prefixes ...string) (string, error) {
	if name == "" || filepath.Base(name) != name {
		return "", fmt.Errorf("invalid restore journal path %q", name)
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return filepath.Join(parent, name), nil
		}
	}
	return "", fmt.Errorf("invalid restore journal path %q", name)
}

func readRestoreJournal(path, dataDir string) (restoreJournal, string, string, error) {
	var journal restoreJournal
	content, err := os.ReadFile(path)
	if err != nil {
		return journal, "", "", err
	}
	if err := json.Unmarshal(content, &journal); err != nil {
		return journal, "", "", fmt.Errorf("decode interrupted restore journal: %w", err)
	}
	if journal.DataDir != filepath.Base(dataDir) {
		return journal, "", "", fmt.Errorf("restore journal data directory %q does not match %q", journal.DataDir, filepath.Base(dataDir))
	}
	parent := filepath.Dir(dataDir)
	previousDir, err := resolveRestoreJournalPath(parent, journal.PreviousDir, restorePreviousPrefix)
	if err != nil {
		return journal, "", "", err
	}
	stageDir, err := resolveRestoreJournalPath(parent, journal.StageDir, restoreStagePrefix)
	if err != nil || strings.HasPrefix(journal.StageDir, restorePreviousPrefix) {
		if err == nil {
			err = fmt.Errorf("invalid restore stage path %q", journal.StageDir)
		}
		return journal, "", "", err
	}
	if journal.PreviousKeyFile != "" {
		if _, err := resolveRestoreJournalPath(parent, journal.PreviousKeyFile, restorePreviousKeyPrefix); err != nil {
			return journal, "", "", err
		}
	}
	return journal, previousDir, stageDir, nil
}

func removeRestoreMarkers(pendingMarker, committedMarker string) {
	for _, marker := range []string{pendingMarker, committedMarker} {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			logger.Errorf("dbcore", "[restore] failed to remove transaction marker %s: %v", marker, err)
		}
	}
}

func retireInterruptedRestoreArchive(dataDir string) {
	archivePath := filepath.Join(dataDir, "backup.zip")
	failedPath := filepath.Join(dataDir, "backup.interrupted-"+time.Now().UTC().Format("20060102-150405.000000000")+".zip")
	if err := os.Rename(archivePath, failedPath); err != nil && !os.IsNotExist(err) {
		logger.Errorf("dbcore", "[restore] previous data restored but interrupted package could not be renamed: %v", err)
	}
}

var publishExternalInstanceKeyFn = publishExternalInstanceKey

// rollbackRestoredDirectory replaces dataDir (which may be non-empty, empty, or
// absent after a failed or interrupted publish) with previousDir. Any existing
// contents in dataDir are relocated aside first so relocateDirectory cannot
// merge previousDir over stale restored files, and removed once previousDir is
// safely back in place.
func rollbackRestoredDirectory(dataDir, previousDir, failedPrefix string) error {
	if failedPrefix == "" {
		failedPrefix = ".lite-restore-failed-*"
	}
	failedDir, err := os.MkdirTemp(filepath.Dir(dataDir), failedPrefix)
	if err != nil {
		return fmt.Errorf("reserve failed restore path: %w", err)
	}
	if err := os.RemoveAll(failedDir); err != nil {
		return fmt.Errorf("prepare failed restore path: %w", err)
	}
	activeMoved := false
	if _, err := os.Stat(dataDir); err == nil {
		if err := relocateDirectory(dataDir, failedDir); err != nil {
			return fmt.Errorf("move failed restored data aside: %w", err)
		}
		activeMoved = true
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect failed restored data: %w", err)
	}
	if err := relocateDirectory(previousDir, dataDir); err != nil {
		if activeMoved {
			_ = relocateDirectory(failedDir, dataDir)
		}
		return fmt.Errorf("restore previous data directory: %w", err)
	}
	if activeMoved {
		if err := os.RemoveAll(failedDir); err != nil {
			logger.Errorf("dbcore", "[restore] previous data restored but failed directory %s could not be removed: %v", failedDir, err)
		}
	}
	return nil
}

func recoverInterruptedRestore(dataDir string) error {
	absDataDir, pendingMarker, committedMarker, err := restoreMarkerPaths(dataDir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(pendingMarker); err != nil {
		if os.IsNotExist(err) {
			if removeErr := os.Remove(committedMarker); removeErr != nil && !os.IsNotExist(removeErr) {
				return fmt.Errorf("remove completed restore marker: %w", removeErr)
			}
			return nil
		}
		return fmt.Errorf("inspect interrupted restore marker: %w", err)
	}

	journal, previousDir, stageDir, err := readRestoreJournal(pendingMarker, absDataDir)
	if err != nil {
		return err
	}
	previousKeyPath := ""
	if journal.PreviousKeyFile != "" {
		previousKeyPath = filepath.Join(filepath.Dir(absDataDir), journal.PreviousKeyFile)
	}
	if _, err := os.Stat(committedMarker); err == nil {
		if err := os.RemoveAll(previousDir); err != nil {
			return fmt.Errorf("finish committed restore cleanup: %w", err)
		}
		if err := os.RemoveAll(stageDir); err != nil {
			return fmt.Errorf("remove committed restore staging directory: %w", err)
		}
		if previousKeyPath != "" {
			_ = os.Remove(previousKeyPath)
		}
		removeRestoreMarkers(pendingMarker, committedMarker)
		logger.Infof("dbcore", "[restore] completed cleanup for a restore committed before interruption")
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect committed restore marker: %w", err)
	}

	if _, err := os.Stat(previousDir); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("inspect previous restore directory: %w", err)
		}
		if _, err := os.Stat(absDataDir); err != nil {
			return fmt.Errorf("restore transaction is incomplete and neither active nor previous data is available: %w", err)
		}
		if err := os.RemoveAll(stageDir); err != nil {
			return fmt.Errorf("remove unpublished restore staging directory: %w", err)
		}
		if previousKeyPath != "" {
			_ = os.Remove(previousKeyPath)
		}
		removeRestoreMarkers(pendingMarker, committedMarker)
		return nil
	}

	if err := rollbackRestoredDirectory(absDataDir, previousDir, ".lite-restore-interrupted-*"); err != nil {
		return fmt.Errorf("recover previous data after interrupted restore: %w", err)
	}
	if previousKeyPath != "" {
		if err := restoreExternalInstanceKey(previousKeyPath); err != nil {
			logger.Errorf("dbcore", "[restore] previous data recovered but instance key could not be restored")
		}
		_ = os.Remove(previousKeyPath)
	}
	instancekey.Reload()
	retireInterruptedRestoreArchive(absDataDir)
	if err := os.RemoveAll(stageDir); err != nil {
		logger.Errorf("dbcore", "[restore] previous data recovered but staging directory could not be removed: %v", err)
	}
	removeRestoreMarkers(pendingMarker, committedMarker)
	logger.Infof("dbcore", "[restore] interrupted startup detected; previous data recovered")
	return nil
}

func (r *stagedRestore) Commit() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return nil
	}
	if err := writeRestoreMarker(r.committedMarker, []byte("committed\n")); err != nil {
		return fmt.Errorf("persist committed restore state: %w", err)
	}
	r.finished = true
	if r.previousKeyPath != "" {
		if err := os.Remove(r.previousKeyPath); err != nil && !os.IsNotExist(err) {
			logger.Errorf("dbcore", "[restore] backup was verified and committed, but the previous instance key backup could not be removed")
		}
	}
	if err := os.RemoveAll(r.previousDir); err != nil {
		logger.Errorf("dbcore", "[restore] backup was verified and committed, but the previous staging directory could not be removed: %v", err)
		return nil
	}
	removeRestoreMarkers(r.pendingMarker, r.committedMarker)
	logger.Infof("dbcore", "[restore] backup verified and committed; previous data saved to %s", r.preRestorePath)
	return nil
}

func (r *stagedRestore) Rollback() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return nil
	}
	if err := rollbackRestoredDirectory(r.dataDir, r.previousDir, ".lite-restore-failed-*"); err != nil {
		return err
	}
	if r.previousKeyPath != "" {
		if err := restoreExternalInstanceKey(r.previousKeyPath); err != nil {
			logger.Errorf("dbcore", "[restore] previous data restored but instance key could not be restored")
		}
		_ = os.Remove(r.previousKeyPath)
	}
	instancekey.Reload()
	failedArchive := filepath.Join(r.dataDir, "backup.failed-"+time.Now().UTC().Format("20060102-150405")+".zip")
	if err := os.Rename(filepath.Join(r.dataDir, "backup.zip"), failedArchive); err != nil && !os.IsNotExist(err) {
		logger.Errorf("dbcore", "[restore] previous data restored but failed package could not be renamed: %v", err)
	}
	removeRestoreMarkers(r.pendingMarker, r.committedMarker)
	r.finished = true
	logger.Infof("dbcore", "[restore] startup validation failed; previous data restored")
	return nil
}

func resolveStagedMainDatabase(stageDir string) (string, error) {
	targetBase := filepath.Base(resolveDatabaseFile())
	if targetBase == "" || targetBase == "." {
		targetBase = "lite.db"
	}
	target := filepath.Join(stageDir, targetBase)
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}
	if !strings.EqualFold(targetBase, "lite.db") {
		defaultDB := filepath.Join(stageDir, "lite.db")
		if _, err := os.Stat(defaultDB); err == nil {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				src := defaultDB + suffix
				dst := target + suffix
				if _, err := os.Stat(src); err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return "", err
				}
				if err := os.Rename(src, dst); err != nil {
					return "", fmt.Errorf("rename %s to %s: %w", src, dst, err)
				}
			}
			return target, nil
		}
	}
	return target, nil
}

func restoreStagedBackup(dataDir string) (*stagedRestore, error) {
	if err := recoverInterruptedRestore(dataDir); err != nil {
		return nil, fmt.Errorf("recover interrupted restore: %w", err)
	}
	backupZipPath := filepath.Join(dataDir, "backup.zip")
	if _, err := os.Stat(backupZipPath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect staged backup: %w", err)
	}

	stageDir, err := os.MkdirTemp(filepath.Dir(dataDir), ".lite-restore-*")
	if err != nil {
		return nil, fmt.Errorf("create restore staging directory: %w", err)
	}
	stagePublished := false
	defer func() {
		if !stagePublished {
			_ = os.RemoveAll(stageDir)
		}
	}()
	encodedKey, err := inspectArchiveInstanceKey(backupZipPath)
	if err != nil {
		return nil, err
	}
	if err := unzipToDir(backupZipPath, stageDir); err != nil {
		return nil, fmt.Errorf("extract backup into staging directory: %w", err)
	}
	mainDB, err := resolveStagedMainDatabase(stageDir)
	if err != nil {
		return nil, fmt.Errorf("resolve restored database: %w", err)
	}
	if err := validateRestoredSQLite(mainDB, filepath.Base(mainDB)); err != nil {
		return nil, err
	}
	if err := validateStagedBackupSecrets(mainDB, encodedKey); err != nil {
		return nil, err
	}
	if err := stageRestoredInstanceKey(stageDir, dataDir, encodedKey); err != nil {
		return nil, fmt.Errorf("stage restored instance key: %w", err)
	}
	metricsPath := filepath.Join(stageDir, "metrics.db")
	if _, err := os.Stat(metricsPath); err == nil {
		if err := validateRestoredSQLite(metricsPath, "metrics.db"); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect restored metrics.db: %w", err)
	}
	_ = os.Remove(filepath.Join(stageDir, "lite-backup-markup"))
	if err := os.MkdirAll(filepath.Join(stageDir, "theme"), 0o755); err != nil {
		return nil, fmt.Errorf("prepare restored theme directory: %w", err)
	}

	backupDir := filepath.Join(filepath.Dir(dataDir), "backup")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return nil, fmt.Errorf("create pre-restore backup directory: %w", err)
	}
	timestamp := time.Now().UTC().Format("20060102-150405")
	preRestorePath := filepath.Join(backupDir, fmt.Sprintf("pre-restore-%s.zip", timestamp))
	if err := zipDirectoryExcluding(dataDir, preRestorePath, map[string]struct{}{backupZipPath: {}}); err != nil {
		return nil, fmt.Errorf("preserve current data before restore: %w", err)
	}

	oldDir, err := os.MkdirTemp(filepath.Dir(dataDir), ".lite-restore-old-*")
	if err != nil {
		return nil, fmt.Errorf("reserve previous data path: %w", err)
	}
	if err := os.RemoveAll(oldDir); err != nil {
		return nil, fmt.Errorf("prepare previous data path: %w", err)
	}
	absDataDir, pendingMarker, committedMarker, err := restoreMarkerPaths(dataDir)
	if err != nil {
		return nil, err
	}
	previousKeyPath, err := backupExternalInstanceKey(dataDir)
	if err != nil {
		return nil, fmt.Errorf("preserve current instance key: %w", err)
	}
	journal := restoreJournal{
		DataDir:     filepath.Base(absDataDir),
		PreviousDir: filepath.Base(oldDir),
		StageDir:    filepath.Base(stageDir),
	}
	if previousKeyPath != "" {
		journal.PreviousKeyFile = filepath.Base(previousKeyPath)
	}
	journalData, err := json.Marshal(journal)
	if err != nil {
		_ = os.Remove(previousKeyPath)
		return nil, fmt.Errorf("encode restore transaction journal: %w", err)
	}
	if err := writeRestoreMarker(pendingMarker, journalData); err != nil {
		_ = os.Remove(previousKeyPath)
		return nil, fmt.Errorf("persist restore transaction journal: %w", err)
	}
	if err := relocateDirectory(dataDir, oldDir); err != nil {
		removeRestoreMarkers(pendingMarker, committedMarker)
		_ = os.Remove(previousKeyPath)
		return nil, fmt.Errorf("move current data aside: %w", err)
	}
	if err := relocateDirectory(stageDir, dataDir); err != nil {
		rollbackErr := rollbackRestoredDirectory(dataDir, oldDir, ".lite-restore-failed-*")
		if rollbackErr != nil {
			return nil, fmt.Errorf("publish restored data: %v; restore previous data: %w", err, rollbackErr)
		}
		removeRestoreMarkers(pendingMarker, committedMarker)
		_ = os.Remove(previousKeyPath)
		return nil, fmt.Errorf("publish restored data: %w", err)
	}
	if err := publishExternalInstanceKeyFn(dataDir, encodedKey, previousKeyPath); err != nil {
		rollbackErr := rollbackRestoredDirectory(dataDir, oldDir, ".lite-restore-failed-*")
		if rollbackErr != nil {
			return nil, fmt.Errorf("publish restored instance key: %v; restore previous data: %w", err, rollbackErr)
		}
		removeRestoreMarkers(pendingMarker, committedMarker)
		_ = os.Remove(previousKeyPath)
		instancekey.Reload()
		return nil, fmt.Errorf("publish restored instance key: %w", err)
	}
	instancekey.Reload()
	stagePublished = true
	logger.Infof("dbcore", "[restore] backup published for startup validation; previous data remains available")
	return &stagedRestore{
		dataDir:         dataDir,
		previousDir:     oldDir,
		stageDir:        stageDir,
		preRestorePath:  preRestorePath,
		pendingMarker:   pendingMarker,
		committedMarker: committedMarker,
		previousKeyPath: previousKeyPath,
	}, nil
}

var (
	instance       *gorm.DB
	readInstance   *gorm.DB
	readPoolMu     sync.RWMutex
	readPoolClosed bool
	readLogConfig  *gorm.Config
	once           sync.Once
	initErr        error
	pendingRestore *stagedRestore
)

// SystemVersionKey 是记录“上次启动所用版本标识”的配置键（存于 configs 表），
// 随配置库一起备份/恢复，避免额外的裸文件依赖。
const SystemVersionKey = "system_version"

// versionID 是当前构建的版本标识，由 SetVersionID 在 Initialize 前注入。
var versionID string

// dbFileExistedAtStartup 记录本次进程启动、打开数据库之前 lite.db 是否已存在，
// 用于区分“全新安装”与“从旧版升级（无版本标记）”。在 doInitialize 打开数据库
// 之前采集。
var dbFileExistedAtStartup bool

// SetVersionID 设置当前构建的版本标识（通常为 CurrentVersion+"-"+VersionHash），
// 用于版本升级检测与自动备份。应在 Initialize() 之前调用；为空则跳过升级备份。
func SetVersionID(id string) {
	versionID = id
}

// resolveDatabaseFile 返回当前使用的 SQLite 数据库文件路径。
func resolveDatabaseFile() string {
	dbFile := flags.DatabaseFile
	if dbFile == "" {
		dbFile = "./data/lite.db"
	}
	return dbFile
}

// backupOnVersionUpgrade 在检测到版本升级时，把当前 ./data 打包到
// ./backup/upgrade-{time}.zip，便于升级（含 metrics 迁移）异常时回滚。
//
// 版本标识存放于配置库（configs 表，键 system_version），因此本函数必须在
// config.SetDb 之后、一次性 metrics 迁移（InitStores）之前调用。
//
// 触发规则：
//   - versionID 为空：跳过（未注入版本，如部分测试场景）。
//   - 配置中无版本且启动前无数据库文件：全新安装，仅写版本，不备份。
//   - 配置中无版本但启动前已有数据库文件：从无版本标记的旧稳定版升级，备份。
//   - 配置中版本与当前不同：版本升级，备份。
//   - 配置中版本与当前一致：无需备份。
//
// 备份失败不阻止启动，但打印明确错误；备份成功（或无需备份）后写入/更新版本。
// 新的 upgrade-*.zip 写完之后，只保留这一份。写失败或文件为空时不删已有备份。
// 回滚用的 self-update 目录不在这里清理。
func backupOnVersionUpgrade() {
	if versionID == "" {
		return
	}

	prevVersion, readErr := config.GetAs[string](SystemVersionKey)
	prevVersion = strings.TrimSpace(prevVersion)
	versionRecorded := readErr == nil && prevVersion != ""

	// 版本未变化，无需备份。
	if versionRecorded && prevVersion == versionID {
		return
	}

	// 全新安装：配置中无版本且启动前无数据库文件，直接写版本不备份。
	if !versionRecorded && !dbFileExistedAtStartup {
		writeVersionMarker()
		return
	}

	// Snapshot through the existing SQLite connection. Reading/closing the live
	// database or SHM with os.File would release this process's POSIX locks.
	if instance == nil {
		logger.Errorf("dbcore", "[upgrade-backup] main database is not initialized")
		return
	}
	sqlDB, err := instance.DB()
	if err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to get main database connection: %v", err)
		return
	}
	if err := os.MkdirAll("./backup", 0755); err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to create backup dir: %v", err)
		return
	}
	tsName := time.Now().UTC().Format("20060102-150405")
	bakPath := filepath.Join("./backup", fmt.Sprintf("upgrade-%s.zip", tsName))
	backupZipPath := filepath.Join(".", "data", "backup.zip")
	if zipErr := createUpgradeBackup(sqlDB, "./data", bakPath, map[string]struct{}{backupZipPath: {}}); zipErr != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to backup ./data before upgrade (from %q to %q): %v", prevVersion, versionID, zipErr)
		return
	}
	logger.Infof("dbcore", "[upgrade-backup] ./data backed up to %s before upgrade (from %q to %q)", bakPath, prevVersion, versionID)
	pruneUpgradeBackups("./backup", bakPath)

	writeVersionMarker()
}

// pruneUpgradeBackups removes older upgrade-*.zip files after the new archive
// is on disk. Other backup files and directories are left alone. If the new
// archive is missing or empty, nothing is deleted.
func pruneUpgradeBackups(dir, keep string) {
	keepPath, err := filepath.Abs(keep)
	if err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to resolve new backup path: %v", err)
		return
	}
	info, err := os.Stat(keepPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		logger.Errorf("dbcore", "[upgrade-backup] keeping older backups because %s is not a completed archive", keep)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to list backups: %v", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "upgrade-") || !strings.HasSuffix(name, ".zip") {
			continue
		}
		path, err := filepath.Abs(filepath.Join(dir, name))
		if err != nil || path == keepPath {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			logger.Errorf("dbcore", "[upgrade-backup] failed to remove old backup %s: %v", path, err)
		}
	}
}

// writeVersionMarker 将当前 versionID 写入配置库。
func writeVersionMarker() {
	if err := config.Set(SystemVersionKey, versionID); err != nil {
		logger.Errorf("dbcore", "[upgrade-backup] failed to persist version marker: %v", err)
	}
}

func buildSQLiteDSN(databaseFile string) string {
	if databaseFile == "" {
		databaseFile = "./data/lite.db"
	}

	params := "_busy_timeout=5000&_txlock=immediate&_journal_mode=WAL&_synchronous=NORMAL"
	separator := "?"
	if strings.Contains(databaseFile, "?") {
		separator = "&"
	}

	if strings.HasPrefix(databaseFile, "file:") {
		return databaseFile + separator + params
	}

	if databaseFile == ":memory:" {
		return "file::memory:?cache=shared&" + params
	}

	return "file:" + filepath.ToSlash(databaseFile) + separator + params
}

func buildSQLiteReadDSN(databaseFile string) (string, bool) {
	return buildSQLiteReadDSNWithPoolConfig(databaseFile, readDatabasePoolConfig())
}

func stripSQLiteDSNParam(dsn, key string) string {
	base, query, ok := strings.Cut(dsn, "?")
	if !ok {
		return dsn
	}
	parts := strings.Split(query, "&")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		name, _, _ := strings.Cut(part, "=")
		if strings.EqualFold(name, key) {
			continue
		}
		kept = append(kept, part)
	}
	if len(kept) == 0 {
		return base
	}
	return base + "?" + strings.Join(kept, "&")
}

func buildSQLiteReadDSNWithPoolConfig(databaseFile string, poolCfg sqliteReadPoolConfig) (string, bool) {
	if databaseFile == "" {
		databaseFile = "./data/lite.db"
	}
	if databaseFile == ":memory:" || strings.Contains(strings.ToLower(databaseFile), "mode=memory") {
		return "", false
	}

	params := fmt.Sprintf("mode=ro&_busy_timeout=5000&_query_only=1&_cache_size=-%d", poolCfg.CacheSizeKB)
	if strings.HasPrefix(databaseFile, "file:") {
		cleaned := stripSQLiteDSNParam(databaseFile, "mode")
		separator := "?"
		if strings.Contains(cleaned, "?") {
			separator = "&"
		}
		return cleaned + separator + params, true
	}
	separator := "?"
	if strings.Contains(databaseFile, "?") {
		separator = "&"
	}
	return "file:" + filepath.ToSlash(databaseFile) + separator + params, true
}

// Initialize 显式初始化数据库连接与表结构，仅执行一次。
// 与 GetDBInstance 不同，Initialize 返回错误而非直接退出进程，
// 便于启动生命周期统一处理错误、以及在测试/CLI 命令中做隔离。
func Initialize() error {
	once.Do(func() {
		initErr = doInitialize()
	})
	return initErr
}

// GetDBInstance 返回全局数据库实例。
// 为兼容既有大量调用点，这里保留“出错即退出”的语义；
// 需要错误处理的启动流程应优先调用 Initialize()。
func GetDBInstance() *gorm.DB {
	if err := Initialize(); err != nil {
		logger.Fatalf("dbcore", "Failed to initialize database: %v", err)
	}
	return instance
}

// GetReadDBInstance returns a read-only SQLite connection pool (WAL concurrent
// readers) for file-backed SQLite databases, falling back to the primary
// instance for in-memory test databases or when the read pool is unavailable.
func GetReadDBInstance() *gorm.DB {
	if err := Initialize(); err != nil {
		logger.Fatalf("dbcore", "Failed to initialize database: %v", err)
	}
	readPoolMu.RLock()
	ro := readInstance
	readPoolMu.RUnlock()
	if ro != nil {
		return ro
	}
	return instance
}

const (
	sqliteWriteDriverName = "sqlite3_lite_rw"
	sqliteReadDriverName  = "sqlite3_lite_ro"
)

var (
	registerSQLiteWriteDriverOnce sync.Once
	registerSQLiteReadDriverOnce  sync.Once
)

func ensureSQLiteWriteDriver() {
	registerSQLiteWriteDriverOnce.Do(func() {
		cacheKB := mainDatabaseCacheSizeKB()
		pragmas := []string{
			"PRAGMA busy_timeout = 5000;",
			"PRAGMA synchronous = NORMAL;",
			"PRAGMA wal_autocheckpoint = 512;",
			"PRAGMA journal_size_limit = 4194304;",
			fmt.Sprintf("PRAGMA cache_size = -%d;", cacheKB),
			"PRAGMA temp_store = MEMORY;",
		}
		sql.Register(sqliteWriteDriverName, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				for _, stmt := range pragmas {
					if _, err := conn.Exec(stmt, nil); err != nil {
						return err
					}
				}
				return nil
			},
		})
	})
}

func ensureSQLiteReadDriver() {
	registerSQLiteReadDriverOnce.Do(func() {
		sql.Register(sqliteReadDriverName, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				_, err := conn.Exec("PRAGMA temp_store = MEMORY;", nil)
				return err
			},
		})
	})
}

func drainAndCloseSQLiteReadPool(old *gorm.DB) {
	if old == nil {
		return
	}
	sqlOld, err := old.DB()
	if err != nil {
		return
	}
	// Immediately drop idle connections and give in-flight reads up to 2s to
	// finish before closing the pool so concurrent callers do not see spurious
	// "sql: database is closed" errors.
	sqlOld.SetMaxIdleConns(0)
	for i := 0; i < 200 && sqlOld.Stats().InUse > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	_ = sqlOld.Close()
}

func initSQLiteReadPool(logConfig *gorm.Config) {
	readPoolMu.Lock()
	readPoolClosed = false
	readLogConfig = logConfig
	readPoolMu.Unlock()
	openSQLiteReadPool(logConfig)
}

func openSQLiteReadPool(logConfig *gorm.Config) {
	if !flags.IsSQLite() {
		return
	}
	readPoolMu.RLock()
	closed := readPoolClosed
	readPoolMu.RUnlock()
	if closed {
		return
	}
	poolCfg := readDatabasePoolConfig()
	readDSN, ok := buildSQLiteReadDSNWithPoolConfig(flags.DatabaseFile, poolCfg)
	if !ok {
		return
	}
	if logConfig == nil {
		logConfig = &gorm.Config{
			Logger:                 logger.NewGormLogger(),
			NowFunc:                func() time.Time { return time.Now().UTC() },
			SkipDefaultTransaction: true,
		}
	}
	ensureSQLiteReadDriver()
	roDB, roErr := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqliteReadDriverName,
		DSN:        readDSN,
	}), logConfig)
	if roErr != nil {
		logger.Errorf("dbcore", "Failed to open SQLite read-only pool (falling back to primary): %v", roErr)
		return
	}
	if sqlRO, dbErr := roDB.DB(); dbErr == nil {
		sqlRO.SetMaxOpenConns(poolCfg.MaxOpenConns)
		sqlRO.SetMaxIdleConns(poolCfg.MaxIdleConns)
		sqlRO.SetConnMaxIdleTime(poolCfg.ConnMaxIdle)
		sqlRO.SetConnMaxLifetime(0)
	}

	readPoolMu.Lock()
	if readPoolClosed {
		readPoolMu.Unlock()
		if sqlRO, dbErr := roDB.DB(); dbErr == nil {
			_ = sqlRO.Close()
		}
		return
	}
	old := readInstance
	readInstance = roDB
	readPoolMu.Unlock()
	drainAndCloseSQLiteReadPool(old)
}

// pauseSQLiteReadPool temporarily closes the read-only SQLite pool so exclusive
// maintenance operations (WAL TRUNCATE / VACUUM) cannot hit SQLITE_BUSY against
// concurrent or idle read connections.
func pauseSQLiteReadPool() func() {
	readPoolMu.Lock()
	old := readInstance
	readInstance = nil
	cfg := readLogConfig
	readPoolMu.Unlock()
	drainAndCloseSQLiteReadPool(old)
	return func() {
		if old != nil {
			openSQLiteReadPool(cfg)
		}
	}
}

// Close 关闭底层数据库连接，供关闭流程调用。
func Close() error {
	var closeErr error
	readPoolMu.Lock()
	readPoolClosed = true
	ro := readInstance
	readInstance = nil
	readPoolMu.Unlock()
	if ro != nil {
		if sqlDB, err := ro.DB(); err != nil {
			closeErr = errors.Join(closeErr, err)
		} else {
			closeErr = errors.Join(closeErr, sqlDB.Close())
		}
	}
	if instance != nil {
		sqlDB, err := instance.DB()
		if err != nil {
			closeErr = errors.Join(closeErr, err)
		} else {
			if flags.IsSQLite() {
				optCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = sqlDB.ExecContext(optCtx, "PRAGMA optimize;")
				cancel()
			}
			closeErr = errors.Join(closeErr, sqlDB.Close())
		}
	}
	rollbackErr := RollbackPendingRestore()
	return errors.Join(closeErr, rollbackErr)
}

func CommitPendingRestore() error {
	if pendingRestore == nil {
		return nil
	}
	if err := pendingRestore.Commit(); err != nil {
		return err
	}
	pendingRestore = nil
	return nil
}

func HasPendingRestore() bool {
	return pendingRestore != nil
}

func RollbackPendingRestore() error {
	if pendingRestore == nil {
		return nil
	}
	err := pendingRestore.Rollback()
	if err == nil {
		pendingRestore = nil
	}
	return err
}

func doInitialize() error {
	var err error

	// Publish the staged package, but keep the previous directory until every
	// startup migration, including metric storage, has completed successfully.
	pendingRestore, err = restoreStagedBackup(filepath.Join(".", "data"))
	if err != nil {
		return fmt.Errorf("restore staged backup: %w", err)
	}
	initialized := false
	defer func() {
		if initialized || pendingRestore == nil {
			return
		}
		readPoolMu.Lock()
		ro := readInstance
		readInstance = nil
		readPoolMu.Unlock()
		if ro != nil {
			if sqlDB, closeErr := ro.DB(); closeErr == nil {
				_ = sqlDB.Close()
			}
		}
		if instance != nil {
			if sqlDB, closeErr := instance.DB(); closeErr == nil {
				_ = sqlDB.Close()
			}
		}
		_ = RollbackPendingRestore()
	}()

	// 记录“打开数据库之前”lite.db 是否已存在，用于区分全新安装与旧版升级。
	// 必须在（可能的）恢复逻辑之后、gorm.Open 之前采集：恢复会解压出旧库，
	// gorm.Open 会创建空库。
	if _, statErr := os.Stat(resolveDatabaseFile()); statErr == nil {
		dbFileExistedAtStartup = true
	}

	logConfig := &gorm.Config{
		Logger:                 logger.NewGormLogger(),
		NowFunc:                func() time.Time { return time.Now().UTC() },
		SkipDefaultTransaction: true,
	}

	// 根据数据库类型选择不同的连接方式
	switch flags.ApplyDatabaseTypeNormalization() {
	case flags.DatabaseTypeSQLite:
		// SQLite 连接
		// 通过 DSN 传入 _busy_timeout / _txlock 等参数，确保连接池中的每一条连接
		// 都生效：
		//   - _busy_timeout=5000：遇到写锁时最多等待 5s 再返回，避免瞬时
		//     "database is locked" 直接失败（仅靠后续 PRAGMA Exec 只作用于
		//     当时执行该语句的单条连接，池内其它连接不生效）。
		//   - _txlock=immediate：事务一开始即获取写锁，避免「先 SELECT 后写」
		//     的锁升级在并发写入下产生死锁式的立即 SQLITE_BUSY。
		//   - _journal_mode=WAL / _synchronous=NORMAL：与下方 PRAGMA 保持一致，
		//     在 DSN 层为所有连接预设。
		dsn := buildSQLiteDSN(flags.DatabaseFile)
		ensureSQLiteWriteDriver()
		instance, err = gorm.Open(sqlite.New(sqlite.Config{
			DriverName: sqliteWriteDriverName,
			DSN:        dsn,
		}), logConfig)
		if err != nil {
			return fmt.Errorf("failed to connect to SQLite3 database: %w", err)
		}
		if sqlDB, dbErr := instance.DB(); dbErr == nil {
			// SQLite 同一时刻只允许一个写者；限制连接数可避免连接池层面的写写竞争。
			// 负载历史每分钟会执行包含读和写的事务，若连接池允许多个连接，容易与
			// ping 结果等短写入撞锁并导致整批负载记录回滚。
			sqlDB.SetMaxOpenConns(1)
			sqlDB.SetMaxIdleConns(1)
			sqlDB.SetConnMaxLifetime(0)
		} else {
			logger.Errorf("dbcore", "Failed to access underlying sql.DB for SQLite tuning: %v", dbErr)
		}
		if !dbFileExistedAtStartup && !strings.Contains(strings.ToLower(dsn), "mode=memory") && flags.DatabaseFile != ":memory:" {
			// Configure incremental auto-vacuum on brand-new SQLite files before
			// creating tables so deleted rows can be reclaimed in small steps
			// without full VACUUM stalls. Because buildSQLiteDSN enables WAL on
			// open (initializing page 1), an immediate VACUUM on the empty DB
			// (<1ms) is required to persist auto_vacuum = INCREMENTAL (2).
			instance.Exec("PRAGMA auto_vacuum = INCREMENTAL; VACUUM;")
		}
		if err := instance.Exec("PRAGMA journal_mode = WAL;").Error; err != nil {
			logger.Errorf("dbcore", "Failed to enable WAL mode for SQLite: %v", err)
		}
		instance.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
	default:
		return fmt.Errorf("unsupported database type: %s (supported: %s)", flags.DatabaseType, flags.SupportedDatabaseTypes())
	}
	if err := migrations.Run(migrations.Context{DB: instance}); err != nil {
		return fmt.Errorf("failed to run startup migrations: %w", err)
	}
	config.SetDb(instance)
	if err := preserveLegacyHTTPSListen(); err != nil {
		return fmt.Errorf("preserve HTTPS listen: %w", err)
	}

	// 配置库就绪后、执行后续 AutoMigrate 之前：
	// 基于配置中的版本标记检测升级并自动备份 ./data，便于回滚。
	backupOnVersionUpgrade()

	// 自动迁移模型
	//
	// 注意：负载/GPU/ping 历史监控数据运行期全部走 metric store（默认 SQLite
	// ./data/metrics.db，或配置的 MySQL/PostgreSQL）。
	// models.Record / models.PingRecord / models.GPURecord 结构体作为
	// metric store 的读写 DTO 保留在 models 包中。

	copyLegacyReturnRouteNotify := instance.Migrator().HasTable("return_route_tasks") &&
		!instance.Migrator().HasColumn("return_route_tasks", "notify_recovery")
	err = instance.AutoMigrate(
		&models.User{},
		&models.PasskeyCredential{},
		&models.Client{},
		&models.ClientDeploymentProfile{},
		&models.Log{},
		&models.Clipboard{},
		&models.LoadNotification{},
		&models.LoadNotificationState{},
		&models.AlertSilence{},
		&models.MetricCleanupJob{},
		&models.OfflineNotification{},
		&models.TrafficReportNotification{},
		&models.TrafficReminderState{},
		&models.TrafficDailyLedger{},
		&models.TrafficCycleFirstDay{},
		&models.TrafficCalibrationAdjustment{},
		&models.PingTask{},
		&models.PingLossNotification{},
		&models.ReturnRouteTask{},
		&models.ReturnRouteTemplate{},
		&models.ReturnRouteStatus{},
		&models.ReturnRouteEvent{},
		&models.ReturnRouteProbeSample{},
		&models.ReturnRouteReachabilityStatus{},
		&models.OidcProvider{},
		&models.MessageSenderProvider{},
		&models.ThemeConfiguration{},
		&models.BillingPriceVersion{},
		&models.BillingFXSnapshot{},
		&models.BillingEntry{},
		&models.MCPLease{},
		&models.MCPToken{},
		&models.MCPClient{},
		&models.MCPAuthorizationRequest{},
		&models.MCPOperation{},
	)
	if err != nil {
		return fmt.Errorf("failed to create tables: %w", err)
	}
	if err := migrations.MigrateExpiryBeijingMidnight(instance); err != nil {
		return fmt.Errorf("failed to migrate expiry timezones: %w", err)
	}
	if err := migrations.MigratePingHealthLossEnabled(instance); err != nil {
		return fmt.Errorf("failed to migrate ping health alerts: %w", err)
	}
	if err := migrations.MigratePingHealthIncidentNotified(instance); err != nil {
		return fmt.Errorf("failed to migrate ping health incident delivery flags: %w", err)
	}
	config.InvalidateCache()
	if err := instance.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS ux_mcp_operations_lease_idem
		ON mcp_operations(lease_id, idempotency_key)
		WHERE idempotency_key IS NOT NULL AND idempotency_key != ''
	`).Error; err != nil {
		return fmt.Errorf("failed to create mcp idempotency index: %w", err)
	}
	if err := instance.Exec(`
		CREATE INDEX IF NOT EXISTS idx_billing_price_versions_open
		ON billing_price_versions(client)
		WHERE effective_to IS NULL
	`).Error; err != nil {
		return fmt.Errorf("failed to create billing open price version index: %w", err)
	}
	// Upgrade legacy (id)-only partial index to covering (fx_snapshot_id, id)
	// so SQLite's query planner prefers it over the single-column fx_snapshot_id index.
	var unbackfilledIdxSQL string
	_ = instance.Raw(
		`SELECT sql FROM sqlite_master WHERE type = 'index' AND name = 'idx_billing_price_versions_unbackfilled_fx'`,
	).Scan(&unbackfilledIdxSQL).Error
	if unbackfilledIdxSQL != "" && !strings.Contains(strings.ToLower(unbackfilledIdxSQL), "(fx_snapshot_id") {
		if err := instance.Exec(`DROP INDEX IF EXISTS idx_billing_price_versions_unbackfilled_fx`).Error; err != nil {
			return fmt.Errorf("failed to drop legacy billing unbackfilled fx index: %w", err)
		}
	}
	if err := instance.Exec(`
		CREATE INDEX IF NOT EXISTS idx_billing_price_versions_unbackfilled_fx
		ON billing_price_versions(fx_snapshot_id, id)
		WHERE fx_snapshot_id IS NULL AND price_micros > 0 AND currency_valid = 1
	`).Error; err != nil {
		return fmt.Errorf("failed to create billing unbackfilled fx index: %w", err)
	}
	if err := billing.EnsureInitialPriceVersions(instance, time.Now().UTC()); err != nil {
		return fmt.Errorf("failed to initialize billing price versions: %w", err)
	}
	if err := billing.ReconcileStoredCurrencies(instance); err != nil {
		return fmt.Errorf("failed to reconcile billing currencies: %w", err)
	}
	if err := billing.ApplyUpgradeFX(context.Background(), instance, nil, ""); err != nil {
		return fmt.Errorf("failed to lock billing FX for upgrade: %w", err)
	}
	if copyLegacyReturnRouteNotify {
		if err := instance.Exec("UPDATE return_route_tasks SET notify_recovery = notify").Error; err != nil {
			return fmt.Errorf("failed to migrate return route notification settings: %w", err)
		}
	}
	if err := migrateLegacyReturnRouteLines(instance); err != nil {
		return fmt.Errorf("failed to migrate return route line names: %w", err)
	}
	if err := migrations.MigrateTrafficResetDayFromTags(instance); err != nil {
		return fmt.Errorf("failed to migrate traffic reset days: %w", err)
	}
	if err := migrations.MigrateLegacyCustomTrafficCycleKeys(instance, time.Now().UTC()); err != nil {
		return fmt.Errorf("failed to migrate custom traffic cycle keys: %w", err)
	}
	config.InvalidateCache()
	if err := instance.AutoMigrate(
		&models.Session{},
	); err != nil {
		logger.Errorf("dbcore", "Failed to create Session table, it may already exist: %v", err)
	}
	if err := instance.AutoMigrate(
		&models.Task{},
		&models.TaskResult{},
	); err != nil {
		logger.Errorf("dbcore", "Failed to create Task and TaskResult table, it may already exist: %v", err)
	}
	if err := instance.AutoMigrate(
		&models.ScheduledExec{},
		&models.ScheduledExecRun{},
	); err != nil {
		return fmt.Errorf("failed to create scheduled exec tables: %w", err)
	}
	if err := cleanupOrphanedClientData(instance); err != nil {
		return fmt.Errorf("failed to clean orphaned client data: %w", err)
	}

	initSQLiteReadPool(logConfig)

	initialized = true
	return nil
}

func cleanupOrphanedPingLossNotifications(db *gorm.DB) error {
	if err := db.Where(`
		NOT EXISTS (
			SELECT 1 FROM clients
			WHERE clients.uuid = ping_loss_notifications.client
		)
		OR NOT EXISTS (
			SELECT 1 FROM ping_tasks
			WHERE ping_tasks.id = ping_loss_notifications.task_id
		)`,
	).Delete(&models.PingLossNotification{}).Error; err != nil {
		return err
	}

	var pingTasks []models.PingTask
	if err := db.Select("id", "clients").Find(&pingTasks).Error; err != nil {
		return fmt.Errorf("list ping tasks for notification reconciliation: %w", err)
	}
	assignedClients := make(map[uint]map[string]struct{}, len(pingTasks))
	for _, task := range pingTasks {
		clients := make(map[string]struct{}, len(task.Clients))
		for _, client := range task.Clients {
			clients[client] = struct{}{}
		}
		assignedClients[task.Id] = clients
	}

	var notifications []models.PingLossNotification
	if err := db.Select("id", "client", "task_id").Find(&notifications).Error; err != nil {
		return fmt.Errorf("list ping loss notifications for assignment reconciliation: %w", err)
	}
	staleIDs := make([]uint, 0)
	for _, notification := range notifications {
		if _, assigned := assignedClients[notification.TaskId][notification.Client]; !assigned {
			staleIDs = append(staleIDs, notification.Id)
		}
	}
	if len(staleIDs) == 0 {
		return nil
	}
	return db.Where("id IN ?", staleIDs).Delete(&models.PingLossNotification{}).Error
}

func cleanupOrphanedClientData(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Migrator().HasTable("return_route_tasks") {
			var orphanTaskIDs []uint
			if err := tx.Model(&models.ReturnRouteTask{}).Where(`NOT EXISTS (
				SELECT 1 FROM clients WHERE clients.uuid = return_route_tasks.client
			)`).Pluck("id", &orphanTaskIDs).Error; err != nil {
				return fmt.Errorf("list orphaned return route tasks: %w", err)
			}
			if len(orphanTaskIDs) > 0 {
				if err := tx.Where("task_id IN ?", orphanTaskIDs).Delete(&models.ReturnRouteEvent{}).Error; err != nil {
					return fmt.Errorf("delete orphaned return route events: %w", err)
				}
				if err := tx.Where("task_id IN ?", orphanTaskIDs).Delete(&models.ReturnRouteStatus{}).Error; err != nil {
					return fmt.Errorf("delete orphaned return route states: %w", err)
				}
				if err := tx.Where("task_id IN ?", orphanTaskIDs).Delete(&models.ReturnRouteProbeSample{}).Error; err != nil {
					return fmt.Errorf("delete orphaned return route samples: %w", err)
				}
				if err := tx.Where("id IN ?", orphanTaskIDs).Delete(&models.ReturnRouteTask{}).Error; err != nil {
					return fmt.Errorf("delete orphaned return route tasks: %w", err)
				}
			}
			if err := tx.Where(`NOT EXISTS (
				SELECT 1 FROM clients WHERE clients.uuid = return_route_reachability_statuses.client
			)`).Delete(&models.ReturnRouteReachabilityStatus{}).Error; err != nil {
				return fmt.Errorf("delete orphaned return route reachability: %w", err)
			}
		}
		for label, model := range map[string]any{
			"load notification states":        &models.LoadNotificationState{},
			"offline notifications":           &models.OfflineNotification{},
			"traffic report notifications":    &models.TrafficReportNotification{},
			"traffic daily ledger":            &models.TrafficDailyLedger{},
			"traffic cycle first days":        &models.TrafficCycleFirstDay{},
			"traffic calibration adjustments": &models.TrafficCalibrationAdjustment{},
			"traffic reminder states":         &models.TrafficReminderState{},
		} {
			if !tx.Migrator().HasTable(model) {
				continue
			}
			if err := tx.Where(`NOT EXISTS (
				SELECT 1 FROM clients WHERE clients.uuid = client
			)`).Delete(model).Error; err != nil {
				return fmt.Errorf("delete orphaned %s: %w", label, err)
			}
		}
		if err := cleanupOrphanedPingLossNotifications(tx); err != nil {
			return err
		}
		if err := tx.Where(`
			NOT EXISTS (SELECT 1 FROM clients WHERE clients.uuid = task_results.client)
			OR NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.task_id = task_results.task_id)
		`).Delete(&models.TaskResult{}).Error; err != nil {
			return fmt.Errorf("delete orphaned task results: %w", err)
		}

		var clients []models.Client
		if err := tx.Select("uuid").Find(&clients).Error; err != nil {
			return fmt.Errorf("list clients for orphan cleanup: %w", err)
		}
		validClients := make(map[string]struct{}, len(clients))
		for _, client := range clients {
			validClients[client.UUID] = struct{}{}
		}

		var pingTasks []models.PingTask
		if err := tx.Select("id", "clients").Find(&pingTasks).Error; err != nil {
			return fmt.Errorf("list ping tasks for orphan cleanup: %w", err)
		}
		for _, task := range pingTasks {
			remaining, changed := keepKnownClients(task.Clients, validClients)
			if changed {
				if err := tx.Model(&models.PingTask{}).Where("id = ?", task.Id).Update("clients", remaining).Error; err != nil {
					return fmt.Errorf("clean ping task %d clients: %w", task.Id, err)
				}
			}
		}

		var loadNotifications []models.LoadNotification
		if err := tx.Select("id", "clients").Find(&loadNotifications).Error; err != nil {
			return fmt.Errorf("list load notifications for orphan cleanup: %w", err)
		}
		if err := cleanupOrphanedLoadNotificationStates(tx, loadNotifications); err != nil {
			return err
		}
		for _, notification := range loadNotifications {
			remaining, changed := keepKnownClients(notification.Clients, validClients)
			if len(remaining) == 0 {
				if err := tx.Delete(&models.LoadNotification{}, notification.Id).Error; err != nil {
					return fmt.Errorf("delete empty load notification %d: %w", notification.Id, err)
				}
				continue
			}
			if !changed {
				continue
			}
			if err := tx.Model(&models.LoadNotification{}).Where("id = ?", notification.Id).Update("clients", remaining).Error; err != nil {
				return fmt.Errorf("clean load notification %d clients: %w", notification.Id, err)
			}
		}

		var commandTasks []models.Task
		if err := tx.Select("task_id", "clients").Find(&commandTasks).Error; err != nil {
			return fmt.Errorf("list command tasks for orphan cleanup: %w", err)
		}
		for _, task := range commandTasks {
			remaining, changed := keepKnownClients(task.Clients, validClients)
			if len(remaining) == 0 {
				if err := tx.Where("task_id = ?", task.TaskId).Delete(&models.TaskResult{}).Error; err != nil {
					return fmt.Errorf("delete empty command task %s results: %w", task.TaskId, err)
				}
				if err := tx.Where("task_id = ?", task.TaskId).Delete(&models.Task{}).Error; err != nil {
					return fmt.Errorf("delete empty command task %s: %w", task.TaskId, err)
				}
				continue
			}
			if !changed {
				continue
			}
			if err := tx.Model(&models.Task{}).Where("task_id = ?", task.TaskId).Update("clients", remaining).Error; err != nil {
				return fmt.Errorf("clean command task %s clients: %w", task.TaskId, err)
			}
		}

		if err := billing.CloseOrphanedPriceVersions(tx, time.Now()); err != nil {
			return fmt.Errorf("close orphaned billing versions: %w", err)
		}
		return nil
	})
}

func cleanupOrphanedLoadNotificationStates(db *gorm.DB, notifications []models.LoadNotification) error {
	if !db.Migrator().HasTable(&models.LoadNotificationState{}) {
		return nil
	}
	assigned := make(map[uint]map[string]struct{}, len(notifications))
	for _, notification := range notifications {
		clients := make(map[string]struct{}, len(notification.Clients))
		for _, client := range notification.Clients {
			clients[client] = struct{}{}
		}
		assigned[notification.Id] = clients
	}
	var states []models.LoadNotificationState
	if err := db.Select("notification_id", "client").Find(&states).Error; err != nil {
		return fmt.Errorf("list load notification states for reconciliation: %w", err)
	}
	for _, state := range states {
		if _, ok := assigned[state.NotificationID][state.Client]; ok {
			continue
		}
		if err := db.Where("notification_id = ? AND client = ?", state.NotificationID, state.Client).
			Delete(&models.LoadNotificationState{}).Error; err != nil {
			return fmt.Errorf("delete orphaned load notification state: %w", err)
		}
	}
	return nil
}

func keepKnownClients(clients models.StringArray, valid map[string]struct{}) (models.StringArray, bool) {
	remaining := make(models.StringArray, 0, len(clients))
	changed := false
	for _, client := range clients {
		if _, ok := valid[client]; !ok {
			changed = true
			continue
		}
		remaining = append(remaining, client)
	}
	return remaining, changed
}
