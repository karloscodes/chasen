package main

import (
	"compress/gzip"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/karloscodes/chasen/internal/engine"
	_ "modernc.org/sqlite"
)

// A backup is one directory named by its UTC time. It holds one gzip file for
// each SQLite database in the volumes of the app:
//
//	/var/matcha/<app>/backups/20261001T120000Z/data/db.sqlite3.gz
//
// The offsite copy has the same layout: <app>/snapshots/20261001T120000Z/data/db.sqlite3.gz
// The live replica of Litestream is next to it, in <app>/live/.
const stampLayout = "20060102T150405Z"

func backupsDir(name string) string { return appDir(name) + "/backups" }

// dirSize adds up the sizes of the files under dir, but not under the
// directories that skip names.
func dirSize(dir string, skip func(name string) bool) int64 {
	var total int64
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && path != dir && skip != nil && skip(d.Name()) {
			return filepath.SkipDir
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// localBackups returns the stamps of the complete backups, newest first.
func localBackups(name string) []string {
	entries, _ := os.ReadDir(backupsDir(name))
	var stamps []string
	for _, e := range entries {
		if _, err := time.Parse(stampLayout, e.Name()); err == nil && e.IsDir() {
			stamps = append(stamps, e.Name())
		}
	}
	slices.Sort(stamps)
	slices.Reverse(stamps)
	return stamps
}

// findDatabases returns the SQLite files in the volumes of an app, relative to dir.
// It reads the file header, so the file name does not matter.
//
// A process that closes a file loses every lock it holds on that file. So the
// live replica gives the files it holds in open: those count as databases and
// stay closed. A -wal or -shm file is never a database, and is never opened.
func findDatabases(dir string, open map[string]os.FileInfo) ([]string, error) {
	var dbs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		// Skip what is not live data: the backups, the databases a restore moved
		// aside, and the local state of the live replica.
		if err == nil && d.IsDir() && (d.Name() == "backups" || strings.HasPrefix(d.Name(), "pre-restore-") || strings.HasSuffix(d.Name(), "-litestream")) {
			return fs.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if strings.HasSuffix(path, "-wal") || strings.HasSuffix(path, "-shm") {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		// The app can turn a part of the path into a link at any moment: the
		// walk saw a file, and the open must find the same file there.
		if !linkFree(dir, path) {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if os.SameFile(open[path], info) {
			dbs = append(dbs, rel)
			return nil
		}
		// No link at the end, and no wait on a pipe that the app put there.
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil
		}
		defer f.Close()
		if opened, err := f.Stat(); err != nil || !os.SameFile(opened, info) {
			return nil
		}
		header := make([]byte, 16)
		if _, err := io.ReadFull(f, header); err == nil && string(header) == "SQLite format 3\x00" {
			dbs = append(dbs, rel)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return dbs, err
}

// sqliteDB opens a database with the SQLite that is inside this binary.
func sqliteDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // the timeout below is a setting of the connection
	if _, err := db.Exec("PRAGMA busy_timeout = 30000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return db, nil
}

func sqliteExec(path, statement string, args ...any) error {
	db, err := sqliteDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(statement, args...); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func checkIntegrity(path string) error {
	db, err := sqliteDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if result != "ok" {
		return fmt.Errorf("%s fails the integrity check: %s", path, result)
	}
	return nil
}

// snapshot writes a consistent, checked, compressed copy of a live database.
// VACUUM INTO reads one snapshot of the database, so the app can keep writing.
func snapshot(db, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	raw := strings.TrimSuffix(dst, ".gz")
	defer os.Remove(raw)
	if err := sqliteExec(db, "VACUUM INTO ?", raw); err != nil {
		return err
	}
	if err := checkIntegrity(raw); err != nil {
		return err
	}
	return gzipFile(raw, dst)
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return out.Sync()
}

func gunzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, zr); err != nil {
		return err
	}
	return out.Sync()
}

// backupFiles returns the files of one local backup, relative to its directory.
func backupFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return err
	})
	return files, err
}

// backupApp backs up every SQLite database of the app. It returns the stamp
// of the backup, or "" when the app has no database yet.
func backupApp(name string, cfg serverConfig) (string, error) {
	dbs, err := findDatabases(appDir(name), nil)
	if err != nil || len(dbs) == 0 {
		return "", err
	}

	stamp, tmp, err := claimBackup(name)
	if err != nil {
		return "", err
	}
	dir := strings.TrimSuffix(tmp, ".tmp")
	// Build the backup in its .tmp directory. A backup that stops halfway never shows as complete.
	defer os.RemoveAll(tmp)
	for _, db := range dbs {
		path := filepath.Join(appDir(name), db)
		// The copy must be of the file of the app, and stay so while it runs.
		before, err := os.Lstat(path)
		if err != nil || !linkFree(appDir(name), path) {
			return "", fmt.Errorf("%s changed while it was backed up: it is not a file of %s now", db, name)
		}
		if err := snapshot(path, filepath.Join(tmp, db+".gz")); err != nil {
			return "", err
		}
		if after, err := os.Lstat(path); err != nil || !os.SameFile(before, after) || !linkFree(appDir(name), path) {
			return "", fmt.Errorf("%s changed while it was backed up: the backup of %s is not kept", db, name)
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}

	if s3 := cfg.Backup.S3; s3 != nil {
		for _, db := range dbs {
			if err := s3.putFile(name+"/snapshots/"+stamp+"/"+db+".gz", filepath.Join(dir, db+".gz")); err != nil {
				return stamp, fmt.Errorf("the backup %s is on the server, but the offsite copy failed: %w", stamp, err)
			}
		}
	}
	return stamp, prune(name, cfg)
}

// claimBackup takes the name of a new backup of the app: the time of now, to the
// second, or a later second when a backup has that one. Backups run in more than
// one process (a deploy holds the lock; `chasen-server backup` and the hourly run
// do not), so a look for a free name is not enough: two looks in the same second
// both see it free. Making the .tmp directory is the claim, because only one
// os.Mkdir of a path succeeds. It returns the stamp and the .tmp directory, which
// the caller owns and removes.
func claimBackup(name string) (stamp, tmp string, err error) {
	if err := os.MkdirAll(backupsDir(name), 0700); err != nil {
		return "", "", err
	}
	for try := range 5 {
		if try > 0 {
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		}
		stamp = time.Now().UTC().Format(stampLayout)
		dir := filepath.Join(backupsDir(name), stamp)
		if err := os.Mkdir(dir+".tmp", 0700); errors.Is(err, fs.ErrExist) {
			continue // another backup builds this one now
		} else if err != nil {
			return "", "", err
		}
		if exists(dir) { // another backup finished with this name
			os.Remove(dir + ".tmp")
			continue
		}
		return stamp, dir + ".tmp", nil
	}
	return "", "", fmt.Errorf("no free name for a backup of %s: %s and the 4 seconds before it are taken", name, stamp)
}

// printBackup runs one backup and tells the user about it.
func printBackup(name string, cfg serverConfig) error {
	stamp, err := backupApp(name, cfg)
	if err != nil {
		return err
	}
	if stamp == "" {
		fmt.Printf("%s: no SQLite database in %s yet\n", name, appDir(name))
		return nil
	}
	where := "on the server only"
	if cfg.Backup.S3 != nil {
		where = "on the server and offsite"
	}
	fmt.Printf("%s: backup %s (%s)\n", name, stamp, where)
	return nil
}

// backedUp reports an app whose data Chasen backs up. An app says no with
// `backup: false` in chasen.yml: a demo that makes its data again at each
// start. Then it has no snapshots, no live replica, and no restore from the
// bucket at a deploy.
func backedUp(name string) bool {
	settings, err := loadSettings(name)
	return err != nil || !settings.NoBackup
}

// forgetBackups cleans up after an app that turned its backups off: its
// live replica leaves the bucket. A replica that nothing updates is a copy
// of an old state, and it would stay there forever. The snapshots from
// before stay: they are backups that somebody may want.
func forgetBackups(name string, cfg serverConfig) error {
	if cfg.Backup.S3 == nil {
		return nil
	}
	keys, err := cfg.Backup.S3.list(name + "/live/")
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := cfg.Backup.S3.delete(key); err != nil {
			return err
		}
	}
	if len(keys) > 0 {
		fmt.Printf("%s: removed its live replica from the bucket (%d files). chasen.yml says backup: false\n", name, len(keys))
	}
	return nil
}

// backupAll backs up every app. `serve` runs it each hour. It calls the heartbeat
// URL only when every backup worked, so a monitor can alert when backups stop.
func backupAll() error {
	cfg, err := loadServerConfig()
	if err != nil {
		return err
	}
	apps, err := listApps()
	if err != nil {
		return err
	}

	var failed []string
	for _, name := range engine.ListAppsSorted(apps) {
		if !backedUp(name) {
			// No new backups. What it has from before must not stay forever.
			if err := forgetBackups(name, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "%s: cannot remove its old backups: %v\n", name, err)
			}
			continue
		}
		if err := printBackup(name, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "%s: backup failed: %v\n", name, err)
			failed = append(failed, name)
		}
	}
	// A stopped replica must not stay silent: this makes the run fail, and the heartbeat stops.
	if cfg.Backup.S3 != nil && replicaPID() == 0 {
		fmt.Fprintln(os.Stderr, "the live replica does not run. Check: docker logs chasen-server")
		failed = append(failed, "live replica")
	}
	// A replica that runs and does not get its files into the bucket must not
	// stay silent either: a wrong key, a full bucket, a store that refuses.
	if cfg.Backup.S3 != nil {
		behind, err := replicasBehind("", time.Now())
		if err != nil {
			fmt.Fprintf(os.Stderr, "cannot read the state of the live replica: %v\n", err)
		}
		for _, line := range behind {
			fmt.Fprintln(os.Stderr, line+". Check: docker logs chasen-server")
		}
		if err != nil || len(behind) > 0 {
			failed = append(failed, "live replica")
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("backup failed for: %s", strings.Join(failed, ", "))
	}
	if cfg.Backup.HeartbeatURL != "" {
		resp, err := http.Get(cfg.Backup.HeartbeatURL)
		if err != nil {
			return fmt.Errorf("heartbeat: %w", err)
		}
		resp.Body.Close()
	}
	return nil
}

// expired returns the stamps that the retention rules do not keep.
// The rules keep every backup of the 24 hours before the newest one: so the
// backup before a deploy stays for a day, also when another one comes in the
// same hour. Then the newest backup of each of the last 24 hours, 7 days,
// 4 weeks, and 6 months that have a backup.
func expired(stamps []string) []string {
	rules := []struct {
		bucket func(time.Time) string
		count  int
	}{
		{func(t time.Time) string { return t.Format("2006010215") }, 24},
		{func(t time.Time) string { return t.Format("20060102") }, 7},
		{func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprint(y, w) }, 4},
		{func(t time.Time) string { return t.Format("200601") }, 6},
	}

	sorted := slices.Clone(stamps)
	slices.Sort(sorted)
	slices.Reverse(sorted)

	keep := map[string]bool{}
	var newest time.Time
	for _, stamp := range sorted {
		if t, err := time.Parse(stampLayout, stamp); err == nil {
			if newest.IsZero() {
				newest = t
			}
			if newest.Sub(t) < 24*time.Hour {
				keep[stamp] = true
			}
		}
	}
	for _, rule := range rules {
		seen := map[string]bool{}
		for _, stamp := range sorted {
			t, err := time.Parse(stampLayout, stamp)
			if err != nil {
				keep[stamp] = true // not ours: never delete it
				continue
			}
			if b := rule.bucket(t); !seen[b] && len(seen) < rule.count {
				seen[b] = true
				keep[stamp] = true
			}
		}
	}

	var drop []string
	for _, stamp := range sorted {
		if !keep[stamp] {
			drop = append(drop, stamp)
		}
	}
	return drop
}

// prune applies the retention rules on the server and offsite. Each side uses
// its own list, so an empty server never empties the offsite copy.
func prune(name string, cfg serverConfig) error {
	for _, stamp := range expired(localBackups(name)) {
		if err := os.RemoveAll(filepath.Join(backupsDir(name), stamp)); err != nil {
			return err
		}
	}

	s3 := cfg.Backup.S3
	if s3 == nil {
		return nil
	}
	remote, err := offsiteBackups(name, s3)
	if err != nil {
		return err
	}
	for _, stamp := range expired(slices.Collect(maps.Keys(remote))) {
		for _, key := range remote[stamp] {
			if err := s3.delete(key); err != nil {
				return err
			}
		}
	}
	return nil
}

// offsiteBackups returns the object keys of each offsite backup, by stamp.
func offsiteBackups(name string, s3 *s3Config) (map[string][]string, error) {
	keys, err := s3.list(name + "/snapshots/")
	if err != nil {
		return nil, err
	}
	backups := map[string][]string{}
	for _, key := range keys {
		stamp, _, _ := strings.Cut(strings.TrimPrefix(key, name+"/snapshots/"), "/")
		backups[stamp] = append(backups[stamp], key)
	}
	return backups, nil
}

func serverBackups(name string) error {
	cfg, err := loadServerConfig()
	if err != nil {
		return err
	}
	local := localBackups(name)
	offsite := map[string][]string{}
	if cfg.Backup.S3 != nil {
		if offsite, err = offsiteBackups(name, cfg.Backup.S3); err != nil {
			return err
		}
	}

	all := slices.Clone(local)
	for stamp := range offsite {
		if !slices.Contains(all, stamp) {
			all = append(all, stamp)
		}
	}
	slices.Sort(all)
	slices.Reverse(all)
	for _, stamp := range all {
		var where []string
		if slices.Contains(local, stamp) {
			where = append(where, "server")
		}
		if _, ok := offsite[stamp]; ok {
			where = append(where, "offsite")
		}
		// The size is last, so a client that knows two columns still reads them.
		size := ""
		if slices.Contains(local, stamp) {
			size = "  " + megabytes(dirSize(backupsDir(name)+"/"+stamp, nil))
		}
		fmt.Printf("%s  %-16s%s\n", stamp, strings.Join(where, " + "), size)
	}
	if len(all) == 0 {
		fmt.Println("No backups.")
	}
	// The rule of `status`: the daemon runs and copies a database of the app.
	// Not a list of the live replica in the bucket: a client asks for the
	// backups often, and each list is a request that a store like R2 charges,
	// one for each 1,000 files of the replica.
	if cfg.Backup.S3 != nil && backedUp(name) && replicaPID() != 0 && replicating(name) {
		fmt.Println("live              offsite, continuous")
	}
	return nil
}

var errNoBackups = errors.New("no backups")

// serverRestore replaces the databases of the app with a backup. The source is
// a backup stamp, "live" for the live replica, or "" for the newest backup.
func serverRestore(name, source string) error {
	cfg, err := loadServerConfig()
	if err != nil {
		return err
	}
	app, err := loadApp(name)
	if err != nil {
		return err
	}

	// Unpack and check the backup while the app still runs. The downtime is only the swap.
	var staged map[string]string
	if source == "live" {
		if cfg.Backup.S3 == nil {
			return errors.New("no live replica: this server has no bucket. Set one on the server with: chasen-server bucket")
		}
		if staged, err = stageLive(name, cfg.Backup.S3); err == nil && len(staged) == 0 {
			err = errors.New("the live replica has no database for this app")
		}
	} else {
		if source, err = fetchBackup(name, source, cfg); err == nil {
			staged, err = stageBackup(name, source)
		}
	}
	if err != nil {
		return err
	}

	m := engineFor(name)
	if err := pauseReplica(); err != nil {
		return err
	}
	// The jobs write to the databases too: they stop first, and start again after.
	if jobs := runningJobs(name); jobs != "" {
		stopContainer(jobs)
	}
	m.StopApp()
	aside, swapErr := swap(name, staged)
	if err := m.DeployApp(app); err != nil {
		return fmt.Errorf("the app did not start after the restore: %w", err)
	}
	if settings, _ := loadSettings(name); settings.Jobs != "" {
		if err := swapJobs(name, settings.Jobs); err != nil {
			return fmt.Errorf("the jobs did not start after the restore: %w", err)
		}
	}
	if swapErr != nil {
		return swapErr
	}
	fmt.Printf("Restored %s from %s. The previous databases are in %s\n", name, source, aside)
	return nil
}

// fetchBackup makes sure the backup is on the server and returns its stamp.
// An empty stamp means the newest backup, on the server or offsite.
func fetchBackup(name, stamp string, cfg serverConfig) (string, error) {
	local := localBackups(name)
	offsite := map[string][]string{}
	if cfg.Backup.S3 != nil {
		var err error
		if offsite, err = offsiteBackups(name, cfg.Backup.S3); err != nil {
			return "", err
		}
	}

	if stamp == "" {
		all := append(slices.Collect(maps.Keys(offsite)), local...)
		if len(all) == 0 {
			return "", errNoBackups
		}
		stamp = slices.Max(all)
	}
	if _, err := time.Parse(stampLayout, stamp); err != nil {
		return "", fmt.Errorf("invalid backup %q. Run `chasen backups` to see the list", stamp)
	}
	if slices.Contains(local, stamp) {
		return stamp, nil
	}
	keys, ok := offsite[stamp]
	if !ok {
		return "", fmt.Errorf("no backup %s. Run `chasen backups` to see the list", stamp)
	}

	dir := filepath.Join(backupsDir(name), stamp)
	tmp := dir + ".tmp"
	defer os.RemoveAll(tmp)
	for _, key := range keys {
		rel := strings.TrimPrefix(key, name+"/snapshots/"+stamp+"/")
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("unsafe object key %q", key)
		}
		if err := cfg.Backup.S3.getFile(key, filepath.Join(tmp, rel)); err != nil {
			return "", err
		}
	}
	return stamp, os.Rename(tmp, dir)
}

// stageBackup unpacks and checks every database of a local backup. A staged
// restore maps each database path to a checked copy next to it, ready for swap.
func stageBackup(name, stamp string) (staged map[string]string, err error) {
	dir := filepath.Join(backupsDir(name), stamp)
	files, err := backupFiles(dir)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("backup %s is empty", stamp)
	}

	staged = map[string]string{}
	defer func() {
		if err != nil {
			discard(staged)
		}
	}()
	for _, file := range files {
		db := filepath.Join(appDir(name), strings.TrimSuffix(file, ".gz"))
		if !parentLinkFree(appDir(name), db) {
			return nil, fmt.Errorf("%s is not inside the storage of %s", filepath.Dir(db), name)
		}
		if err := os.MkdirAll(filepath.Dir(db), 0755); err != nil {
			return nil, err
		}
		if staged[db], err = stagingFile(name, db); err != nil {
			return nil, err
		}
		if err := gunzipFile(filepath.Join(dir, file), staged[db]); err != nil {
			return nil, err
		}
		if err := checkIntegrity(staged[db]); err != nil {
			return nil, err
		}
		if isServerDatabase(staged[db]) {
			return nil, fmt.Errorf("the backup %s of %s holds the database of the server, not one of the app: it is not restored", stamp, name)
		}
	}
	return staged, nil
}

// stagingFile returns where a restore prepares a database before the swap: a
// directory of the app that only root can write. The volumes of an app belong
// to the user of its image, so a file staged there could be replaced by a
// link to any file on the server. The scan for databases skips this directory.
func stagingFile(name, db string) (string, error) {
	rel, err := filepath.Rel(appDir(name), db)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is not a database of %s", db, name)
	}
	tmp := filepath.Join(appDir(name), "pre-restore-staging", rel)
	if err := os.MkdirAll(filepath.Dir(tmp), 0700); err != nil {
		return "", err
	}
	os.Remove(tmp)
	return tmp, nil
}

func discard(staged map[string]string) {
	for _, tmp := range staged {
		os.Remove(tmp)
	}
}

// swap puts the staged databases in place. The app must be stopped. It moves
// the current databases to a pre-restore directory and returns that directory.
// It deletes nothing.
func swap(name string, staged map[string]string) (string, error) {
	defer discard(staged)
	aside := filepath.Join(appDir(name), "pre-restore-"+time.Now().UTC().Format(stampLayout))
	for db, tmp := range staged {
		// The restored file gets the owner and the mode of the file it replaces.
		// A link at the place of the database, or of its directory, must not send the write somewhere else.
		if real, err := filepath.EvalSymlinks(filepath.Dir(db)); err != nil || !strings.HasPrefix(real+"/", appDir(name)+"/") {
			return "", fmt.Errorf("%s is not inside the storage of %s", filepath.Dir(db), name)
		}
		owner, err := os.Lstat(db)
		if err != nil || owner.Mode()&fs.ModeSymlink != 0 {
			if owner, err = os.Stat(filepath.Dir(db)); err != nil {
				return "", err
			}
		} else if err := os.Chmod(tmp, owner.Mode().Perm()); err != nil {
			return "", err
		}
		if st, ok := owner.Sys().(*syscall.Stat_t); ok {
			if err := os.Lchown(tmp, int(st.Uid), int(st.Gid)); err != nil {
				return "", err
			}
		}

		rel, _ := filepath.Rel(appDir(name), db)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(aside, rel)), 0700); err != nil {
			return "", err
		}
		// A leftover -wal file would replay old writes into the restored database.
		// The state of the live replica belongs to the old database too.
		state := filepath.Join(filepath.Dir(db), "."+filepath.Base(db)+"-litestream")
		moves := map[string]string{state: filepath.Join(filepath.Dir(filepath.Join(aside, rel)), filepath.Base(state))}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			moves[db+suffix] = filepath.Join(aside, rel) + suffix
		}
		for from, to := range moves {
			if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		if err := os.Rename(tmp, db); err != nil {
			return "", err
		}
	}
	return aside, nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
