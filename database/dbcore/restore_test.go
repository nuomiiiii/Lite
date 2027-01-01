package dbcore

import (
	"archive/zip"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/nuomiiiii/lite/cmd/flags"
)

func createRestoreSQLite(t *testing.T, path, value string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE state (value TEXT); INSERT INTO state VALUES (?)`, value); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeRestoreArchive(t *testing.T, archivePath, databasePath string) {
	writeNamedRestoreArchive(t, archivePath, "lite.db", databasePath)
}

func writeNamedRestoreArchive(t *testing.T, archivePath, zipName, databasePath string) {
	writeRestoreArchiveFiles(t, archivePath, map[string]string{zipName: databasePath})
}

func writeRestoreArchiveFiles(t *testing.T, archivePath string, files map[string]string) {
	t.Helper()
	archive, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(archive)
	for zipName, filePath := range files {
		entry, err := writer.Create(zipName)
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(filePath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(entry, file); err != nil {
			file.Close()
			t.Fatal(err)
		}
		file.Close()
	}
	marker, err := writer.Create("lite-backup-markup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := marker.Write([]byte("backup")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreStagedBackupReplacesDataOnlyAfterValidation(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	restore, err := restoreStagedBackup(dataDir)
	if err != nil {
		t.Fatalf("restore backup: %v", err)
	}
	if restore == nil {
		t.Fatal("restore transaction was not created")
	}
	if err := restore.Commit(); err != nil {
		t.Fatalf("commit restore: %v", err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "new" {
		t.Fatalf("restored value = %q, want new", value)
	}
	archives, err := filepath.Glob(filepath.Join(root, "backup", "pre-restore-*.zip"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("pre-restore archives = %#v, err=%v", archives, err)
	}
}

func TestRestoreStagedBackupKeepsCurrentDataWhenArchiveIsInvalid(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dataDir, "current.txt")
	if err := os.WriteFile(current, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "backup.zip"), []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreStagedBackup(dataDir); err == nil {
		t.Fatal("invalid archive was restored")
	}
	content, err := os.ReadFile(current)
	if err != nil || string(content) != "keep" {
		t.Fatalf("current data changed: %q, err=%v", content, err)
	}
}

func TestRestoreStagedBackupRollsBackAfterStartupFailure(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	restore, err := restoreStagedBackup(dataDir)
	if err != nil {
		t.Fatalf("publish staged restore: %v", err)
	}
	if err := restore.Rollback(); err != nil {
		t.Fatalf("rollback staged restore: %v", err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "old" {
		t.Fatalf("rolled back value = %q, want old", value)
	}
	failed, err := filepath.Glob(filepath.Join(dataDir, "backup.failed-*.zip"))
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed restore archive = %#v, err=%v", failed, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "backup.zip")); !os.IsNotExist(err) {
		t.Fatalf("failed package would be retried: %v", err)
	}
}

func TestCloseRollsBackPendingRestoreWithoutDatabaseHandle(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	restore, err := restoreStagedBackup(dataDir)
	if err != nil {
		t.Fatalf("publish staged restore: %v", err)
	}
	previousInstance, previousRestore := instance, pendingRestore
	readPoolMu.Lock()
	previousReadInstance, previousReadClosed := readInstance, readPoolClosed
	readPoolMu.Unlock()
	instance, pendingRestore = nil, restore
	t.Cleanup(func() {
		instance, pendingRestore = previousInstance, previousRestore
		readPoolMu.Lock()
		readInstance, readPoolClosed = previousReadInstance, previousReadClosed
		readPoolMu.Unlock()
	})
	if err := Close(); err != nil {
		t.Fatalf("close without database handle: %v", err)
	}

	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "old" {
		t.Fatalf("rolled back value = %q, want old", value)
	}
}

func TestInterruptedRestoreRollsBackBeforeCommit(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	if _, err := restoreStagedBackup(dataDir); err != nil {
		t.Fatalf("publish staged restore: %v", err)
	}
	if err := recoverInterruptedRestore(dataDir); err != nil {
		t.Fatalf("recover interrupted restore: %v", err)
	}

	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "old" {
		t.Fatalf("recovered value = %q, want old", value)
	}
	interrupted, err := filepath.Glob(filepath.Join(dataDir, "backup.interrupted-*.zip"))
	if err != nil || len(interrupted) != 1 {
		t.Fatalf("interrupted restore archive = %#v, err=%v", interrupted, err)
	}
}

func TestInterruptedRestoreKeepsDataAfterCommitMarker(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	restore, err := restoreStagedBackup(dataDir)
	if err != nil {
		t.Fatalf("publish staged restore: %v", err)
	}
	if err := writeRestoreMarker(restore.committedMarker, []byte("committed\n")); err != nil {
		t.Fatalf("write committed marker: %v", err)
	}
	if err := recoverInterruptedRestore(dataDir); err != nil {
		t.Fatalf("finish interrupted commit: %v", err)
	}

	db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != "new" {
		t.Fatalf("committed value = %q, want new", value)
	}
	if _, err := os.Stat(restore.previousDir); !os.IsNotExist(err) {
		t.Fatalf("previous directory still exists: %v", err)
	}
}

func TestRestoreStagedBackupRejectsKomariOnlyArchive(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	newDatabase := filepath.Join(root, "new.db")
	createRestoreSQLite(t, newDatabase, "from-komari")
	writeNamedRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), "komari.db", newDatabase)

	previous := flags.DatabaseFile
	t.Cleanup(func() { flags.DatabaseFile = previous })
	flags.DatabaseFile = filepath.Join(dataDir, "lite.db")

	if _, err := restoreStagedBackup(dataDir); err == nil {
		t.Fatal("komari.db-only archive was unexpectedly accepted")
	}
}

func TestRestoreStagedBackupFallsBackWhenDataDirCannotBeRenamed(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
	if err := os.WriteFile(filepath.Join(dataDir, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	newDatabase := filepath.Join(root, "new.db")
	writeFakeSQLite(t, newDatabase, "new")
	writeRestoreArchive(t, filepath.Join(dataDir, "backup.zip"), newDatabase)

	previous := renameDirectory
	t.Cleanup(func() { renameDirectory = previous })
	renameDirectory = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}

	restore, err := restoreStagedBackup(dataDir)
	if err != nil {
		t.Fatalf("restore backup on busy data dir: %v", err)
	}
	if restore == nil {
		t.Fatal("restore transaction was not created")
	}
	if _, err := os.Stat(dataDir); err != nil {
		t.Fatalf("data directory must remain in place: %v", err)
	}
	if err := restore.Commit(); err != nil {
		t.Fatalf("commit restore: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(dataDir, "lite.db"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "new") {
		t.Fatalf("restored lite.db = %q, want payload new", content)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "keep.txt")); !os.IsNotExist(err) {
		t.Fatal("previous files should have been moved aside")
	}
}

func writeFakeSQLite(t *testing.T, path, payload string) {
	t.Helper()
	createRestoreSQLite(t, path, payload)
}

func TestRestoreStagedBackupRollsBackCleanlyOnExternalKeyPublishFailure(t *testing.T) {
	for _, busyMount := range []bool{false, true} {
		name := "rename"
		if busyMount {
			name = "busy-mount"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				t.Fatal(err)
			}
			createRestoreSQLite(t, filepath.Join(dataDir, "lite.db"), "old")
			if err := os.WriteFile(filepath.Join(dataDir, "old-only.txt"), []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}

			newDB := filepath.Join(root, "new.db")
			createRestoreSQLite(t, newDB, "new")
			extraFile := filepath.Join(root, "extraneous.txt")
			if err := os.WriteFile(extraFile, []byte("must-not-remain"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeRestoreArchiveFiles(t, filepath.Join(dataDir, "backup.zip"), map[string]string{
				"lite.db":                 newDB,
				"extraneous-restored.txt": extraFile,
			})

			origPublish := publishExternalInstanceKeyFn
			t.Cleanup(func() { publishExternalInstanceKeyFn = origPublish })
			publishExternalInstanceKeyFn = func(dataDir, encoded, previousPath string) error {
				return errors.New("simulated external instance key publish failure")
			}

			if busyMount {
				origRename := renameDirectory
				t.Cleanup(func() { renameDirectory = origRename })
				renameDirectory = func(oldpath, newpath string) error {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
				}
			}

			if _, err := restoreStagedBackup(dataDir); err == nil {
				t.Fatal("restoreStagedBackup succeeded despite external key publish failure")
			}

			db, err := sql.Open("sqlite3", filepath.Join(dataDir, "lite.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var value string
			if err := db.QueryRow(`SELECT value FROM state`).Scan(&value); err != nil {
				t.Fatal(err)
			}
			if value != "old" {
				t.Fatalf("rolled back value = %q, want old", value)
			}
			gotOld, err := os.ReadFile(filepath.Join(dataDir, "old-only.txt"))
			if err != nil || string(gotOld) != "keep" {
				t.Fatalf("old-only.txt missing or altered: %q err=%v", gotOld, err)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "extraneous-restored.txt")); !os.IsNotExist(err) {
				t.Fatalf("extraneous restored file leaked into rolled-back dataDir: err=%v", err)
			}
			leftovers, err := filepath.Glob(filepath.Join(root, ".lite-restore-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(leftovers) != 0 {
				t.Fatalf("leftover restore files/dirs remained: %v", leftovers)
			}
		})
	}
}
