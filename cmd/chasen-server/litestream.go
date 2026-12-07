package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/benbjohnson/litestream"
	lss3 "github.com/benbjohnson/litestream/s3"

	"github.com/karloscodes/chasen/protocol"
)

// The live replica. Litestream is inside this binary. `chasen-server replicate`
// is a daemon, started by `serve`, that streams every change of every app database to the S3
// bucket, one interval behind at most (`chasen bucket --every`, one minute by
// default). The hourly backups are the checked copies with a long history. The
// live replica is the copy that loses almost nothing when the server dies.

func replicaLockPath() string { return root() + "/etc/chasen/replica.lock" }

// replicaLock stays open for the life of the process. A closed file drops its lock.
var replicaLock *os.File

func openReplicaLock() error {
	if err := os.MkdirAll(filepath.Dir(replicaLockPath()), 0755); err != nil {
		return err
	}
	var err error
	replicaLock, err = os.OpenFile(replicaLockPath(), os.O_CREATE|os.O_RDWR, 0600)
	return err
}

// replicaPID returns the process id of the running daemon, or 0.
func replicaPID() int {
	if replicaLock == nil && openReplicaLock() != nil {
		return 0
	}
	lk := syscall.Flock_t{Type: syscall.F_WRLCK}
	if err := syscall.FcntlFlock(replicaLock.Fd(), syscall.F_GETLK, &lk); err != nil || lk.Type == syscall.F_UNLCK {
		return 0
	}
	return int(lk.Pid)
}

// pauseReplica stops the daemon and keeps it stopped until this process exits.
// The daemon makes a last sync before it stops. `serve` starts it again, and
// it waits for the lock.
func pauseReplica() error {
	if pid := replicaPID(); pid != 0 {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	return waitForReplicaLock()
}

func waitForReplicaLock() error {
	if replicaLock == nil {
		if err := openReplicaLock(); err != nil {
			return err
		}
	}
	return syscall.FcntlFlock(replicaLock.Fd(), syscall.F_SETLKW, &syscall.Flock_t{Type: syscall.F_WRLCK})
}

func replicaClient(s3 *s3Config, name, rel string) *lss3.ReplicaClient {
	c := lss3.NewReplicaClient()
	c.AccessKeyID, c.SecretAccessKey = s3.AccessKeyID, s3.SecretAccessKey
	c.Region, c.Bucket, c.Endpoint = s3.Region, s3.Bucket, s3.Endpoint
	c.Path = name + "/live/" + rel
	c.ForcePathStyle = true
	// R2 limits concurrent uploads. Litestream sends 2 parts of a file at once
	// there, not 5, when it reads the endpoint from a URL. This client is built
	// by hand, so it sets the same here.
	if litestream.IsCloudflareR2Endpoint(s3.Endpoint) {
		c.Concurrency = lss3.DefaultR2Concurrency
	}
	return c
}

// The retention of the live replica. The replica has one job: bring a
// database back to its newest state when the server is lost. The history is
// the job of the snapshots, which keep 6 months. So the replica keeps the
// least that does its job: one full copy each day, at 00:00 UTC, and full
// copies for one day. After each full copy Litestream deletes the full copy
// of the day before, and every file of changes from before that full copy:
// it keeps the changes since the full copy that it deleted, in case a restore
// that started earlier still reads them. So the replica holds one full copy
// and the changes of one to two days. The first cleanup is at the second
// midnight, because the first one has no older full copy to delete.
//
// These are the defaults of Litestream today. They are written here so that
// a new version of the library cannot change what a bucket costs.
const (
	replicaFullCopyEvery   = 24 * time.Hour
	replicaKeepsFullCopies = 24 * time.Hour
)

// What the replica costs. A store like R2 charges each upload and each list
// of the bucket (a "Class A operation"), so the cost is the count of requests,
// not the size. With the timers of Litestream, a server with 7 apps sent
// 350,000 requests a day, day and night: about $45 a month.
//
// Litestream writes down the changes of a database at each interval of the
// database (DB.MonitorInterval), and uploads each file on its own. So the
// interval sets the number of uploads. A database that writes 5 times a
// second, measured: with one second, 86,400 uploads a day; with one minute,
// about 3,100 (a file of changes and one of its checkpoint each minute), and
// 10,000 requests in all with the merges and their lists. The interval is also
// what a server that dies loses: the writes of the last interval. And it is
// what the -wal file holds, because Litestream folds it into the database only
// at a sync: at 5,000 writes a second, 2 GB with one minute, 36 MB with one
// second. The owner
// chooses it with `chasen bucket --every`, up to 30 minutes, for internal
// tools. The replica keeps the interval of Litestream (Replica.SyncInterval,
// one second): it looks for a new file each second, which costs no request,
// and uploads it at once. A longer one would only delay the same uploads, and
// leave the replica behind its database for up to an interval, which the
// alerts count (replicaMayBeBehind).
const defaultReplicaEvery = time.Minute

// replicaCleanupEvery is how often Litestream looks for the files of changes
// (level 0) that it may delete. Each look lists every merged file of the
// database (level 1), one request for each 1,000 files, and a busy database
// has thousands. Litestream does it every 15 seconds, for each database, even
// with no write: that was most of the requests. Each merge of a database that
// writes looks too. The files wait 5 minutes longer in the bucket, and a
// restore reads them as well.
const replicaCleanupEvery = 5 * time.Minute

// replicaEvery returns how often the live replica of the server uploads the changes.
func replicaEvery(cfg serverConfig) time.Duration {
	return cmp.Or(cfg.Backup.ReplicaEvery, defaultReplicaEvery)
}

// appReplicaEvery returns how often the live replica uploads the changes of
// an app: `replica_every:` in its chasen.yml, or the interval of the server.
func appReplicaEvery(settings protocol.Settings, cfg serverConfig) time.Duration {
	every, err := time.ParseDuration(settings.ReplicaEvery)
	if err != nil || every < protocol.MinReplicaEvery || every > protocol.MaxReplicaEvery {
		return replicaEvery(cfg)
	}
	return every
}

// shortDuration says an interval the way a person types it: 1s, 30s, 1m, 1m30s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	return s
}

// serverReplicate is the daemon. It replicates each database of each deployed
// app. Every few seconds it looks for databases that are new, gone, or replaced.
func serverReplicate() error {
	// One daemon at a time. A restore holds this lock while it replaces the
	// databases. The settings come after it: `chasen bucket` may change them
	// while this process waits.
	if err := waitForReplicaLock(); err != nil {
		return err
	}
	cfg, err := loadServerConfig()
	if err != nil {
		return err
	}
	if cfg.Backup.S3 == nil {
		return errors.New("no live replica: this server has no bucket")
	}
	// CHASEN_DEBUG=1 shows what Litestream decides at each sync, and why it
	// takes a full copy when it does. It is for a run by hand on the machine
	// of a developer: on a server the API starts this process.
	if os.Getenv("CHASEN_DEBUG") != "" {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return replicate(ctx, cfg)
}

// replicaScanEvery is how often the replica looks for new and replaced
// databases, and writes down how far each replica is.
var replicaScanEvery = 10 * time.Second

// replicate keeps the live replica of every database of every app that has
// backups, until ctx ends. It makes a last sync before it returns.
func replicate(ctx context.Context, cfg serverConfig) error {
	store := litestream.NewStore(nil, litestream.DefaultCompactionLevels)
	store.SnapshotInterval, store.SnapshotRetention = replicaFullCopyEvery, replicaKeepsFullCopies
	store.L0RetentionCheckInterval = replicaCleanupEvery
	if err := store.Open(ctx); err != nil {
		return err
	}
	registered := map[string]os.FileInfo{}
	replicas := map[string]*litestream.DB{} // by the path of the database
	for {
		current := map[string]os.FileInfo{}
		clients := map[string]*lss3.ReplicaClient{}
		intervals := map[string]time.Duration{}
		apps, err := listApps()
		if err != nil {
			slog.Error("cannot read the apps", "error", err)
		}
		for name := range apps {
			settings, err := loadSettings(name)
			if err == nil && settings.NoBackup {
				continue // backup: false in chasen.yml
			}
			every := appReplicaEvery(settings, cfg)
			// The search leaves the registered databases closed: to open and
			// close one would drop the locks of its replica.
			dbs, err := findDatabases(appDir(name), registered)
			if err != nil {
				slog.Error("cannot read the data directory", "app", name, "error", err)
			}
			for _, rel := range dbs {
				path := filepath.Join(appDir(name), rel)
				// Lstat, and no link in the path: see paths.go.
				if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && linkFree(appDir(name), path) {
					current[path], clients[path], intervals[path] = info, replicaClient(cfg.Backup.S3, name, rel), every
				}
			}
		}

		// A restore replaces the file of a database. The replica must start
		// again on the new file. A new interval of the app (its next deploy)
		// starts it again too: a last sync, then the new interval.
		for path, info := range registered {
			// Litestream opens the file itself, a moment after the check. When
			// the file it opened is not the one that was checked, it stops.
			opened := replicas[path].FileInfo()
			if now, ok := current[path]; !ok || !os.SameFile(info, now) || (opened != nil && !os.SameFile(info, opened)) || replicas[path].MonitorInterval != intervals[path] {
				if err := store.UnregisterDB(ctx, path); err != nil {
					slog.Error("cannot stop the replica", "db", path, "error", err)
				}
				delete(registered, path)
				delete(replicas, path)
			}
		}
		for path, info := range current {
			if _, ok := registered[path]; ok {
				continue
			}
			// The database writes down its changes once each interval.
			// The replica uploads that file within a second (see replicaEvery).
			db := litestream.NewDB(path)
			db.MonitorInterval = intervals[path]
			db.Replica = litestream.NewReplicaWithClient(db, clients[path])
			if err := store.RegisterDB(db); err != nil {
				slog.Error("cannot start the replica", "db", path, "error", err)
				continue
			}
			// Litestream sets up a database at its first sync, one interval
			// after the start. Until then a stop makes no last sync, and the
			// merges wait for it and then warn of a corrupted state. One sync
			// now sets it up.
			if err := db.Sync(ctx); err != nil {
				slog.Error("cannot make the first sync of the replica", "db", path, "error", err)
			}
			registered[path], replicas[path] = info, db
		}

		// Write down how far each replica is, for the hourly check and for `status`.
		positions := map[string]replicaPosition{}
		for path, db := range replicas {
			if local, err := db.Pos(); err == nil {
				positions[path] = replicaPosition{Local: uint64(local.TXID), Replica: uint64(db.Replica.Pos().TXID)}
			}
		}
		if err := saveReplicaState(positions, time.Now()); err != nil {
			slog.Error("cannot save the state of the replica", "error", err)
		}

		select {
		case <-ctx.Done():
			return store.Close(context.Background())
		case <-time.After(replicaScanEvery):
		}
	}
}

// liveDatabases returns the databases of the app that have a live replica.
// A replica object has the key <app>/live/<database>/<level>/<file>.ltx
func liveDatabases(name string, s3 *s3Config) ([]string, error) {
	keys, err := s3.list(name + "/live/")
	if err != nil {
		return nil, err
	}
	var dbs []string
	for _, key := range keys {
		rel := filepath.Dir(filepath.Dir(strings.TrimPrefix(key, name+"/live/")))
		if !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("unsafe object key %q", key)
		}
		if !slices.Contains(dbs, rel) {
			dbs = append(dbs, rel)
		}
	}
	return dbs, nil
}

// stageLive restores the newest state of every database of the app from the
// live replica, checked and ready for swap. It returns nothing when the
// replica has no database for the app.
func stageLive(name string, s3 *s3Config) (staged map[string]string, err error) {
	dbs, err := liveDatabases(name, s3)
	if err != nil || len(dbs) == 0 {
		return nil, err
	}
	slog.SetLogLoggerLevel(slog.LevelWarn) // Litestream logs each step at the info level

	staged = map[string]string{}
	defer func() {
		if err != nil {
			discard(staged)
		}
	}()
	for _, rel := range dbs {
		db := filepath.Join(appDir(name), rel)
		if !parentLinkFree(appDir(name), db) {
			return nil, fmt.Errorf("%s is not inside the storage of %s", filepath.Dir(db), name)
		}
		if err := os.MkdirAll(filepath.Dir(db), 0755); err != nil {
			return nil, err
		}
		tmp, err := stagingFile(name, db)
		if err != nil {
			return nil, err
		}
		staged[db] = tmp
		replica := litestream.NewReplicaWithClient(litestream.NewDB(db), replicaClient(s3, name, rel))
		if err := replica.Restore(context.Background(), litestream.RestoreOptions{OutputPath: tmp}); err != nil {
			return nil, fmt.Errorf("live restore of %s failed: %w", rel, err)
		}
		// Fold the -wal file into the database, so the swap moves one complete file.
		if err := sqliteExec(tmp, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return nil, err
		}
		os.Remove(tmp + "-wal")
		os.Remove(tmp + "-shm")
		if err := checkIntegrity(tmp); err != nil {
			return nil, err
		}
		if isServerDatabase(tmp) {
			return nil, fmt.Errorf("the live replica of %s holds the database of the server, not one of the app: it is not restored", name)
		}
	}
	return staged, nil
}

// stageOffsite gets the data of an app that has no data on this server: the
// live replica first, then the newest backup. This is how an app comes back on
// a new server. It returns nothing when there is no copy anywhere.
func stageOffsite(name string, cfg serverConfig) (map[string]string, string, error) {
	if cfg.Backup.S3 != nil {
		staged, err := stageLive(name, cfg.Backup.S3)
		if len(staged) > 0 {
			return staged, "the live replica", nil
		}
		if err != nil {
			fmt.Printf("Warning: %v\nTrying the newest backup.\n", err)
		}
	}
	stamp, err := fetchBackup(name, "", cfg)
	if errors.Is(err, errNoBackups) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	staged, err := stageBackup(name, stamp)
	return staged, "backup " + stamp, err
}
