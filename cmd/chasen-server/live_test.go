package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/karloscodes/chasen/internal/engine"
	"github.com/karloscodes/chasen/protocol"
)

// The live replica against a real S3 store. The app writes from a process of
// its own, as it does from its container: file locks belong to a process, and
// the replica must keep its locks while the app opens and closes the file.
// Run a store first (see s3_test.go), then:
//
//	CHASEN_TEST_S3=http://127.0.0.1:19000 go test -run TestOffsiteLive ./cmd/chasen-server
func TestOffsiteLiveReplica(t *testing.T) {
	slog.SetLogLoggerLevel(slog.LevelWarn) // Litestream logs each sync at the info level

	t.Run("a write after the newest snapshot comes back on a new server", func(t *testing.T) {
		cfg := liveBucket(t)
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name); INSERT INTO orders VALUES ('before the snapshot')")
		if _, err := backupApp("shop", cfg); err != nil {
			t.Fatal(err)
		}
		stop := startReplica(t, cfg)
		synced := waitForReplica(t, "shop", 1, nil)
		appWrite(t, db, "INSERT INTO orders VALUES ('after the snapshot')")
		waitForReplica(t, "shop", 1, synced)
		stop()

		from := loseServerAndRestore(t, cfg, "shop")

		if from != "the live replica" {
			t.Errorf("restored from %q, want the live replica", from)
		}
		if got := query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT group_concat(name, ', ') FROM orders"); got != "before the snapshot, after the snapshot" {
			t.Errorf("orders = %q, want both: the replica has what the snapshot misses", got)
		}
	})

	t.Run("a database that the app makes later has a replica too", func(t *testing.T) {
		cfg := liveBucket(t)
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name); INSERT INTO orders VALUES ('first')")
		stop := startReplica(t, cfg)
		waitForReplica(t, "shop", 1, nil)
		appWrite(t, filepath.Join(dataDir("shop"), "queue.sqlite3"), "PRAGMA journal_mode = wal; CREATE TABLE jobs (name); INSERT INTO jobs VALUES ('mail')")
		waitForReplica(t, "shop", 2, nil)
		stop()

		loseServerAndRestore(t, cfg, "shop")

		if got := query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT name FROM orders"); got != "first" {
			t.Errorf("orders = %q, want first", got)
		}
		if got := query(t, filepath.Join(dataDir("shop"), "queue.sqlite3"), "SELECT name FROM jobs"); got != "mail" {
			t.Errorf("jobs = %q, want mail", got)
		}
	})

	t.Run("after a restore of a snapshot, the replica holds the restored data and what came after", func(t *testing.T) {
		cfg := liveBucket(t)
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name); INSERT INTO orders VALUES ('kept')")
		stamp, err := backupApp("shop", cfg)
		if err != nil {
			t.Fatal(err)
		}
		stop := startReplica(t, cfg)
		synced := waitForReplica(t, "shop", 1, nil)
		appWrite(t, db, "INSERT INTO orders VALUES ('undone by the restore')")
		waitForReplica(t, "shop", 1, synced)
		stop() // a restore pauses the replica, like this
		staged, err := stageBackup("shop", stamp)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := swap("shop", staged); err != nil {
			t.Fatal(err)
		}
		stop = startReplica(t, cfg)
		synced = waitForReplica(t, "shop", 1, nil)
		appWrite(t, db, "INSERT INTO orders VALUES ('after the restore')")
		waitForReplica(t, "shop", 1, synced)
		stop()

		loseServerAndRestore(t, cfg, "shop")

		if got := query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT group_concat(name, ', ') FROM orders"); got != "kept, after the restore" {
			t.Errorf("orders = %q, want the restored data and the write after it, not the write that the restore undid", got)
		}
	})

	// Each upload is a request that a store like R2 charges. The interval of
	// `chasen bucket --every` is the count of uploads, not only their delay.
	t.Run("the interval sets how often the replica uploads, not each write", func(t *testing.T) {
		cfg := liveBucket(t)
		cfg.Backup.ReplicaEvery = 3 * time.Second
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name, body)")
		stop := startReplica(t, cfg)
		synced := waitForReplica(t, "shop", 1, nil)
		before := changeFiles(t, cfg, "shop", "storage/production.sqlite3")
		sampling := make(chan struct{})
		behind := longestBehind("shop", sampling)

		load := heavyWrites(t, db, 9*time.Second, 20)
		waitForReplica(t, "shop", 1, synced)
		close(sampling)
		stop()

		uploads := changeFiles(t, cfg, "shop", "storage/production.sqlite3") - before
		t.Logf("%d writes in 9 seconds made %d uploads; the WAL grew to %d KB", load.rows, uploads, load.walMax>>10)
		if uploads > 5 {
			t.Errorf("%d writes made %d uploads, want one each 3 seconds: 5 at most, with the first and the last", load.rows, uploads)
		}
		// The alerts call a replica behind its database for 10 minutes a
		// failure, and the interval goes up to 30 minutes.
		if longest := <-behind; longest > 2*time.Second {
			t.Errorf("the replica stayed behind its database for %s, want an upload at most: not an interval", longest)
		} else {
			t.Logf("the replica was behind its database for %s at most", longest.Round(time.Millisecond))
		}
		loseServerAndRestore(t, cfg, "shop")
		if got, _ := strconv.Atoi(query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT count(*) FROM orders")); got != load.rows {
			t.Errorf("restored %d orders, want all %d", got, load.rows)
		}
	})

	// Litestream sets up a database at its first sync. Before it, a stop
	// makes no last sync: after a restart of the daemon (a new interval, an
	// update, a restore), the writes until the first interval were lost.
	t.Run("a clean stop right after a start keeps every write", func(t *testing.T) {
		cfg := liveBucket(t)
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name); INSERT INTO orders VALUES ('before the restart')")
		stop := startReplica(t, cfg)
		waitForReplica(t, "shop", 1, nil)
		stop()

		cfg.Backup.ReplicaEvery = time.Minute
		stop = startReplica(t, cfg)
		time.Sleep(time.Second)
		appWrite(t, db, "INSERT INTO orders VALUES ('right after the start')")
		stop()

		loseServerAndRestore(t, cfg, "shop")
		if got := query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT group_concat(name, ', ') FROM orders"); got != "before the restart, right after the start" {
			t.Errorf("orders = %q, want both: a clean stop makes the last sync", got)
		}
	})

	t.Run("backups says live only for an app whose database the replica copies", func(t *testing.T) {
		cfg := liveBucket(t)
		cfg.Token = "token"
		db := liveServer(t, "shop", "production.sqlite3")
		appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name)")
		if err := saveApp("static", engine.AppConfig{Image: "chasen.invalid/static:1", Domain: "static.localhost"}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir("static"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := saveServerConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if replicaLock != nil { // the lock of the server of another test
			replicaLock.Close()
			replicaLock = nil
		}
		daemon := exec.Command(os.Args[0], "-test.run=^TestReplicaProcess$")
		daemon.Env = append(os.Environ(), "CHASEN_TEST_REPLICATE=1")
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { daemon.Process.Signal(syscall.SIGTERM); daemon.Wait() })
		for range 200 {
			if replicaPID() != 0 && replicating("shop") {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		shop, _ := printed(t, func() error { return serverBackups("shop") })
		static, _ := printed(t, func() error { return serverBackups("static") })

		if !strings.Contains(shop, "live") {
			t.Errorf("backups shop = %q, want the live replica", shop)
		}
		if strings.Contains(static, "live") {
			t.Errorf("backups static = %q, want no live replica: the app has no database", static)
		}
	})

	t.Run("an app with replica_every uploads at its own interval, and the others at the interval of the server", func(t *testing.T) {
		cfg := liveBucket(t)
		cfg.Backup.ReplicaEvery = time.Minute
		shop := liveServer(t, "shop", "production.sqlite3")
		if err := saveApp("blog", engine.AppConfig{Image: "chasen.invalid/blog:1", Domain: "blog.localhost"}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dataDir("blog"), 0755); err != nil {
			t.Fatal(err)
		}
		blog := filepath.Join(dataDir("blog"), "production.sqlite3")
		appWrite(t, shop, "PRAGMA journal_mode = wal; CREATE TABLE orders (name, body)")
		appWrite(t, blog, "PRAGMA journal_mode = wal; CREATE TABLE orders (name, body)")
		stop := startReplica(t, cfg)
		waitForReplica(t, "shop", 1, nil)
		waitForReplica(t, "blog", 1, nil)
		// The next deploy of the blog saves its replica_every, while the replica runs.
		if err := saveSettings("blog", protocol.Settings{ReplicaEvery: "2s"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second) // the scan registers the blog again: every 100 ms in the tests
		shopBefore := changeFiles(t, cfg, "shop", "storage/production.sqlite3")
		blogBefore := changeFiles(t, cfg, "blog", "storage/production.sqlite3")

		heavyWrites(t, blog, 6*time.Second, 10)
		heavyWrites(t, shop, 6*time.Second, 10)

		blogUploads := changeFiles(t, cfg, "blog", "storage/production.sqlite3") - blogBefore
		shopUploads := changeFiles(t, cfg, "shop", "storage/production.sqlite3") - shopBefore
		stop()
		t.Logf("in 6 seconds of writes, the blog uploaded %d times, the shop %d times", blogUploads, shopUploads)
		if blogUploads < 2 {
			t.Errorf("the blog uploaded %d times, want one each 2 seconds: its own interval", blogUploads)
		}
		if shopUploads != 0 {
			t.Errorf("the shop uploaded %d times, want none before the minute of the server", shopUploads)
		}
	})

	t.Run("an app that writes 5,000 times a second: the replica keeps up, the WAL stays small, and writes do not wait for it", func(t *testing.T) {
		without, with, lag, restored := heavyApp(t, 5000)

		t.Logf("without the replica: %s", without)
		t.Logf("with the replica:    %s", with)
		t.Logf("the replica had every write %s after the last one", lag.Round(10*time.Millisecond))
		if restored != with.rows {
			t.Errorf("restored %d orders, want all %d that the app wrote", restored, with.rows)
		}
		if lag > 5*time.Second {
			t.Errorf("the replica had every write %s after the last one, want a few seconds", lag)
		}
		if with.walMax > 64<<20 {
			t.Errorf("the WAL grew to %d MB: the replica keeps the database from folding it in", with.walMax>>20)
		}
		if with.max > time.Second {
			t.Errorf("a write waited %s: the replica blocks the app", with.max)
		}
	})

	// With no pause between writes, Litestream finds the database busy at each
	// checkpoint and skips it: the WAL grows for as long as the writes last
	// (500 MB in 4 seconds), and a write waits a second or more at times. The
	// data must still be safe.
	t.Run("an app that writes as fast as it can: every write still comes back", func(t *testing.T) {
		without, with, lag, restored := heavyApp(t, 0)

		t.Logf("without the replica: %s", without)
		t.Logf("with the replica:    %s", with)
		t.Logf("the replica had every write %s after the last one", lag.Round(10*time.Millisecond))
		if restored != with.rows {
			t.Errorf("restored %d orders, want all %d that the app wrote", restored, with.rows)
		}
		if lag > 15*time.Second {
			t.Errorf("the replica had every write %s after the last one, want seconds", lag)
		}
	})
}

// heavyApp makes an app write rate times a second (0: as fast as it can) for
// a few seconds, once on a server with no replica and once with one. Then the
// server with the replica is lost and the app comes back from the bucket.
func heavyApp(t *testing.T, rate int) (without, with writeLoad, lag time.Duration, restored int) {
	t.Helper()
	const writeFor = 4 * time.Second
	cfg := liveBucket(t)
	without = heavyWrites(t, liveServer(t, "solo", "production.sqlite3"), writeFor, rate)
	db := liveServer(t, "shop", "production.sqlite3")
	appWrite(t, db, "PRAGMA journal_mode = wal; CREATE TABLE orders (name, body)")
	stop := startReplica(t, cfg)
	synced := waitForReplica(t, "shop", 1, nil)

	with = heavyWrites(t, db, writeFor, rate)
	lag = replicaSettles(t, "shop", synced)
	stop()
	loseServerAndRestore(t, cfg, "shop")
	restored, _ = strconv.Atoi(query(t, filepath.Join(dataDir("shop"), "production.sqlite3"), "SELECT count(*) FROM orders"))
	return without, with, lag, restored
}

// liveBucket gives each test a new bucket: a replica that a run before left
// in a shared bucket would come back in the restore.
func liveBucket(t *testing.T) serverConfig {
	t.Helper()
	endpoint := os.Getenv("CHASEN_TEST_S3")
	if endpoint == "" {
		t.Skip("set CHASEN_TEST_S3 to the endpoint of an S3 store with the minioadmin credentials")
	}
	s3 := &s3Config{Endpoint: endpoint, Region: "us-east-1", Bucket: fmt.Sprintf("chasen-live-%d", time.Now().UnixNano()),
		AccessKeyID: "minioadmin", SecretAccessKey: "minioadmin"}
	if err := s3.createBucket(); err != nil {
		t.Fatal(err)
	}
	var cfg serverConfig
	cfg.Backup.S3 = s3
	// One second, not the default minute: the tests wait for the replica.
	cfg.Backup.ReplicaEvery = time.Second
	return cfg
}

// longestBehind watches the positions that the replica writes down, until
// stop, and gives the longest time that a database of the app had a
// transaction that its replica had not.
func longestBehind(app string, stop <-chan struct{}) <-chan time.Duration {
	result := make(chan time.Duration, 1)
	go func() {
		var longest time.Duration
		var since time.Time
		for {
			select {
			case <-stop:
				result <- longest
				return
			case <-time.After(50 * time.Millisecond):
			}
			db, err := openServerDB()
			if err != nil {
				continue
			}
			var behind int
			err = db.QueryRow("SELECT count(*) FROM replica_state WHERE app = ? AND replica_txid < local_txid", app).Scan(&behind)
			db.Close()
			if err != nil {
				continue
			}
			if behind == 0 {
				since = time.Time{}
				continue
			}
			if since.IsZero() {
				since = time.Now()
			}
			longest = max(longest, time.Since(since))
		}
	}()
	return result
}

// printed runs f and returns what it printed.
func printed(t *testing.T, f func() error) (string, error) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	ferr := f()
	os.Stdout = stdout
	write.Close()
	out, _ := io.ReadAll(read)
	return string(out), ferr
}

// TestReplicaProcess is the replica daemon of a live test, in a process of
// its own as on a server: it holds the lock that replicaPID reads.
func TestReplicaProcess(t *testing.T) {
	if os.Getenv("CHASEN_TEST_REPLICATE") == "" {
		t.Skip("the daemon of a live test: only as its process")
	}
	if err := serverReplicate(); err != nil {
		t.Fatal(err)
	}
}

// changeFiles counts the files of changes (level 0) of a database in the
// bucket: one for each upload. Litestream deletes them 5 minutes after they
// are merged, so a test sees them all.
func changeFiles(t *testing.T, cfg serverConfig, app, db string) int {
	t.Helper()
	keys, err := cfg.Backup.S3.list(app + "/live/" + db + "/0000/")
	if err != nil {
		t.Fatal(err)
	}
	return len(keys)
}

// liveServer makes a new server with one app, and returns the path of a
// database of that app.
func liveServer(t *testing.T, app, db string) string {
	t.Helper()
	t.Setenv("CHASEN_ROOT", t.TempDir())
	if err := saveApp(app, engine.AppConfig{Image: "chasen.invalid/" + app + ":1", Domain: app + ".localhost"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir(app), 0755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dataDir(app), db)
}

// startReplica runs the replica of the server, as `chasen-server replicate`
// does, until stop. stop makes the last sync.
func startReplica(t *testing.T, cfg serverConfig) (stop func()) {
	t.Helper()
	every := replicaScanEvery
	replicaScanEvery = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- replicate(ctx, cfg) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("replicate: %v", err)
		}
		replicaScanEvery = every
	}
	t.Cleanup(stop)
	return stop
}

// waitForReplica waits until each of the dbs databases of the app has a
// replica with every transaction, past the positions of after. It returns the
// positions then.
func waitForReplica(t *testing.T, app string, dbs int, after map[string]uint64) map[string]uint64 {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		now, ok := replicaPositions(t, app)
		if len(now) == dbs && ok {
			past := true
			for db, txid := range now {
				past = past && txid > after[db]
			}
			if past {
				return now
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the replica of %s did not catch up in a minute", app)
	return nil
}

// replicaSettles waits until the replica of the one database of the app has
// every transaction, and the database has had no new one for longer than
// Litestream takes to see a change. It returns how long after the call the
// replica first had them all.
func replicaSettles(t *testing.T, app string, after map[string]uint64) time.Duration {
	t.Helper()
	const quiet = 1500 * time.Millisecond // Litestream looks at the WAL each second
	start := time.Now()
	var last uint64
	var changed, equal time.Time
	for time.Since(start) < 2*time.Minute {
		now, ok := replicaPositions(t, app)
		for db, local := range now {
			if local != last {
				// A new transaction: the replica must have this one too.
				last, changed, equal = local, time.Now(), time.Time{}
			}
			switch {
			case !ok || local <= after[db]:
				equal = time.Time{}
			case equal.IsZero():
				equal = time.Now()
			}
		}
		if !equal.IsZero() && time.Since(changed) > quiet {
			return equal.Sub(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the replica of %s did not settle in two minutes", app)
	return 0
}

// replicaPositions reads the positions that the replica writes down. ok is
// false while a replica misses a transaction of its database.
func replicaPositions(t *testing.T, app string) (map[string]uint64, bool) {
	t.Helper()
	db, err := openServerDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT db, local_txid, replica_txid FROM replica_state WHERE app = ?", app)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	positions, ok := map[string]uint64{}, true
	for rows.Next() {
		var path string
		var local, replica uint64
		if err := rows.Scan(&path, &local, &replica); err != nil {
			t.Fatal(err)
		}
		positions[path] = local
		ok = ok && local > 0 && replica == local
	}
	return positions, ok
}

// loseServerAndRestore moves to a new, empty server and brings the app back
// from the bucket, as a deploy there does. It returns where the data came from.
func loseServerAndRestore(t *testing.T, cfg serverConfig, app string) string {
	t.Helper()
	liveServer(t, app, "")
	staged, from, err := stageOffsite(app, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := swap(app, staged); err != nil {
		t.Fatal(err)
	}
	return from
}

// appWrite runs SQL in a process of its own, like an app in its container.
func appWrite(t *testing.T, db, statements string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestAppProcess$")
	cmd.Env = append(os.Environ(), "CHASEN_TEST_APP_DB="+db, "CHASEN_TEST_APP_SQL="+statements)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the app failed: %v\n%s", err, out)
	}
}

// writeLoad is what an app measured while it wrote as fast as it could.
type writeLoad struct {
	rows          int
	took          time.Duration // how long the app wrote
	p50, p99, max time.Duration
	walMax        int64 // the largest size of the -wal file
}

func (w writeLoad) String() string {
	return fmt.Sprintf("%d writes (%d a second), each took %s, p99 %s, max %s; the WAL reached %.1f MB",
		w.rows, int(float64(w.rows)/w.took.Seconds()), w.p50, w.p99, w.max, float64(w.walMax)/(1<<20))
}

// heavyWrites makes the app write one order of 1 KB in each transaction, as
// fast as it can, for a while, and watches the size of the WAL meanwhile. The
// app commits with synchronous = NORMAL, as Rails 8 and most apps that write a
// lot do: no wait for the disk at each commit, so thousands each second.
func heavyWrites(t *testing.T, db string, d time.Duration, rate int) writeLoad {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestAppProcess$")
	cmd.Env = append(os.Environ(), "CHASEN_TEST_APP_DB="+db, "CHASEN_TEST_APP_WRITE_FOR="+d.String(), "CHASEN_TEST_APP_RATE="+strconv.Itoa(rate))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	load := writeLoad{took: d}
	for waiting := true; waiting; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the app failed: %v\n%s", err, out.String())
			}
			waiting = false
		case <-time.After(20 * time.Millisecond):
			if info, err := os.Stat(db + "-wal"); err == nil {
				load.walMax = max(load.walMax, info.Size())
			}
		}
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if result, ok := strings.CutPrefix(line, "load "); ok {
			var p50, p99, top int64
			fmt.Sscan(result, &load.rows, &p50, &p99, &top)
			load.p50, load.p99, load.max = time.Duration(p50), time.Duration(p99), time.Duration(top)
		}
	}
	if load.rows == 0 {
		t.Fatalf("the app wrote nothing:\n%s", out.String())
	}
	return load
}

// TestAppProcess is the app of the live tests. It runs only as a process
// that appWrite or heavyWrites starts.
func TestAppProcess(t *testing.T) {
	path := os.Getenv("CHASEN_TEST_APP_DB")
	if path == "" {
		t.Skip("the app of the live tests: only as their process")
	}
	db, err := sqliteDB(path) // with a busy timeout, like the database of an app
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if statements := os.Getenv("CHASEN_TEST_APP_SQL"); statements != "" {
		for _, statement := range strings.Split(statements, ";") {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		return
	}

	d, _ := time.ParseDuration(os.Getenv("CHASEN_TEST_APP_WRITE_FOR"))
	for _, statement := range []string{"PRAGMA journal_mode = wal", "PRAGMA synchronous = normal", "CREATE TABLE IF NOT EXISTS orders (name, body)"} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	body := strings.Repeat("x", 1024)
	rate, _ := strconv.Atoi(os.Getenv("CHASEN_TEST_APP_RATE")) // writes each second; 0 is as fast as it can
	var took []time.Duration
	begin := time.Now()
	for end := begin.Add(d); time.Now().Before(end); {
		if rate > 0 {
			time.Sleep(time.Until(begin.Add(time.Duration(len(took)) * time.Second / time.Duration(rate))))
		}
		start := time.Now()
		if _, err := db.Exec("INSERT INTO orders VALUES (?, ?)", "order", body); err != nil {
			t.Fatal(err)
		}
		took = append(took, time.Since(start))
	}
	slices.Sort(took)
	fmt.Printf("load %d %d %d %d\n", len(took), took[len(took)/2], took[len(took)*99/100], took[len(took)-1])
}
