package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/karloscodes/chasen/internal/engine"
	"github.com/karloscodes/chasen/protocol"
)

// A store that has the bucket already, the way Hetzner answers for a bucket
// made in its console: it refuses to create it again. owner says if the keys
// of the test can write to it.
func storeWithTheBucket(t *testing.T, owner bool) string {
	t.Helper()
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PUT" && r.URL.Path == "/backups":
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`<Error><Code>BucketAlreadyExists</Code><Message>The requested bucket name is not available.</Message></Error>`))
		case !owner:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(store.Close)
	return store.URL
}

func TestBucketThatExistsAlready(t *testing.T) {
	server := func(t *testing.T) {
		t.Helper()
		t.Setenv("CHASEN_ROOT", t.TempDir())
		t.Setenv("S3_SECRET_ACCESS_KEY", "the-secret")
		if err := saveServerConfig(serverConfig{Domain: "example.com", Token: "token"}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a bucket made in the console of the store is taken, when the keys can write to it", func(t *testing.T) {
		server(t)
		store := storeWithTheBucket(t, true)

		err := serverBucket([]string{"--endpoint", store, "--name", "backups", "--access-key-id", "the-id"})

		cfg, _ := loadServerConfig()
		if err != nil || cfg.Backup.S3 == nil || cfg.Backup.S3.Bucket != "backups" {
			t.Errorf("err = %v, bucket = %+v, want the bucket saved", err, cfg.Backup.S3)
		}
	})

	t.Run("a bucket of somebody else changes nothing", func(t *testing.T) {
		server(t)
		store := storeWithTheBucket(t, false)

		err := serverBucket([]string{"--endpoint", store, "--name", "backups", "--access-key-id", "the-id"})

		cfg, _ := loadServerConfig()
		if err == nil || !strings.Contains(err.Error(), "nothing changed") || cfg.Backup.S3 != nil {
			t.Errorf("err = %v, bucket = %+v, want an error and no bucket", err, cfg.Backup.S3)
		}
	})
}

// A store like R2 with a token for one bucket: it checks the signature of
// each request with the secret of the token, answers AccessDenied when the
// signature is wrong, and may not create buckets.
func r2Store(t *testing.T, keyID, secret string) string {
	t.Helper()
	credential := regexp.MustCompile(`Credential=([^/]+)/(\d{8})/([^/]+)/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=([0-9a-f]{64})`)
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := credential.FindStringSubmatch(r.Header.Get("Authorization"))
		date := r.Header.Get("x-amz-date")
		canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), r.URL.RawQuery,
			"host:" + r.Host + "\nx-amz-content-sha256:UNSIGNED-PAYLOAD\nx-amz-date:" + date + "\n",
			"host;x-amz-content-sha256;x-amz-date", "UNSIGNED-PAYLOAD"}, "\n")
		if m == nil || m[1] != keyID {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
			return
		}
		hash := sha256.Sum256([]byte(canonical))
		key := []byte("AWS4" + secret)
		for _, part := range []string{m[2], m[3], "s3", "aws4_request"} {
			mac := hmac.New(sha256.New, key)
			mac.Write([]byte(part))
			key = mac.Sum(nil)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte("AWS4-HMAC-SHA256\n" + date + "\n" + m[2] + "/" + m[3] + "/s3/aws4_request\n" + hex.EncodeToString(hash[:])))
		switch {
		case hex.EncodeToString(mac.Sum(nil)) != m[4], r.URL.Path == "/backups" && r.Method == "PUT":
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(store.Close)
	return store.URL
}

// input makes the input of this process the text, as the API gives the
// body of a request to the command that it runs.
func input(t *testing.T, text string) {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	write.WriteString(text)
	write.Close()
	stdin := os.Stdin
	os.Stdin = read
	t.Cleanup(func() { os.Stdin = stdin; read.Close() })
}

// chasen bucket on a computer sends the secret as the first line of the
// request, and chasen-server bucket on the server reads it from the
// environment: the same values must make the same bucket work.
func TestBucketOfAToken(t *testing.T) {
	server := func(t *testing.T) {
		t.Helper()
		t.Setenv("CHASEN_ROOT", t.TempDir())
		if err := saveServerConfig(serverConfig{Token: "token"}); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "the-secret-of-the-r2-token" // made up: any text signs

	for _, way := range []struct{ name, env, input string }{
		{"the secret in the environment, as chasen-server bucket on the server reads it", secret, ""},
		{"the secret as the first line of the input, as chasen bucket sends it through the API", "", secret + "\n"},
		{"the secret that a person types, with the line end of a terminal", "", secret + "\r\n"},
	} {
		t.Run(way.name, func(t *testing.T) {
			server(t)
			t.Setenv("S3_SECRET_ACCESS_KEY", way.env)
			input(t, way.input)
			store := r2Store(t, "the-key-id", secret)

			err := serverBucket([]string{"--endpoint", store, "--region", "auto", "--name", "backups", "--access-key-id", "the-key-id"})

			cfg, _ := loadServerConfig()
			if err != nil || cfg.Backup.S3 == nil || cfg.Backup.S3.SecretAccessKey != secret {
				t.Errorf("err = %v, bucket = %+v, want the bucket saved with the secret", err, cfg.Backup.S3)
			}
		})
	}

	t.Run("a wrong secret is refused, and nothing changes", func(t *testing.T) {
		server(t)
		t.Setenv("S3_SECRET_ACCESS_KEY", "")
		input(t, "not-the-secret\n")
		store := r2Store(t, "the-key-id", secret)

		err := serverBucket([]string{"--endpoint", store, "--region", "auto", "--name", "backups", "--access-key-id", "the-key-id"})

		cfg, _ := loadServerConfig()
		if err == nil || !strings.Contains(err.Error(), "AccessDenied") || cfg.Backup.S3 != nil {
			t.Errorf("err = %v, bucket = %+v, want AccessDenied and no bucket", err, cfg.Backup.S3)
		}
	})
}

// chasen bucket --every changes how often the live replica uploads, and
// nothing else: it needs no secret, and the bucket stays.
func TestReplicaEvery(t *testing.T) {
	server := func(t *testing.T, bucket bool) {
		t.Helper()
		t.Setenv("CHASEN_ROOT", t.TempDir())
		cfg := serverConfig{Token: "token"}
		if bucket {
			cfg.Backup.S3 = &s3Config{Endpoint: "https://store.invalid", Region: "auto", Bucket: "backups", AccessKeyID: "the-key-id", SecretAccessKey: "the-secret"}
		}
		if err := saveServerConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a server that never set it uploads once a minute", func(t *testing.T) {
		server(t, true)

		cfg, err := loadServerConfig()

		if err != nil {
			t.Fatal(err)
		}
		if got := replicaEvery(cfg); got != time.Minute {
			t.Errorf("the interval = %s, want 1m", got)
		}
	})

	t.Run("a new interval is saved, and the bucket stays as it was", func(t *testing.T) {
		server(t, true)

		err := serverBucket([]string{"--every", "30m"})

		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := loadServerConfig()
		if got := replicaEvery(cfg); got != 30*time.Minute {
			t.Errorf("the interval = %s, want 30m", got)
		}
		if s3 := cfg.Backup.S3; s3 == nil || s3.Bucket != "backups" || s3.SecretAccessKey != "the-secret" {
			t.Errorf("the bucket = %+v, want the one from before", s3)
		}
	})

	t.Run("an interval that is too short or too long changes nothing", func(t *testing.T) {
		for _, every := range []string{"500ms", "31m"} {
			server(t, true)

			err := serverBucket([]string{"--every", every})

			if err == nil || !strings.Contains(err.Error(), "nothing changed") {
				t.Errorf("--every %s: %v, want a refusal", every, err)
			}
			if cfg, _ := loadServerConfig(); replicaEvery(cfg) != time.Minute {
				t.Errorf("--every %s: the interval = %s, want 1m as before", every, replicaEvery(cfg))
			}
		}
	})

	t.Run("--every with a part of a bucket changes nothing", func(t *testing.T) {
		server(t, true)

		err := serverBucket([]string{"--every", "30s", "--region", "eu"})

		if err == nil || !strings.Contains(err.Error(), "nothing changed") {
			t.Errorf("err = %v, want a refusal", err)
		}
		if cfg, _ := loadServerConfig(); replicaEvery(cfg) != time.Minute || cfg.Backup.S3.Region != "auto" {
			t.Errorf("the interval = %s, the region = %s, want 1m and auto as before", replicaEvery(cfg), cfg.Backup.S3.Region)
		}
	})

	// A restore holds the lock of the replica while it stops the app and
	// swaps its databases. A new interval restarts the daemon, not the restore.
	t.Run("a restore that runs finishes, and the interval is saved", func(t *testing.T) {
		server(t, true)
		if replicaLock != nil { // the lock of the server of another test
			replicaLock.Close()
			replicaLock = nil
		}
		marks := filepath.Join(t.TempDir(), "marks")
		restore := exec.Command(os.Args[0], "-test.run=^TestRestoreProcess$")
		restore.Env = append(os.Environ(), "CHASEN_TEST_RESTORE_MARKS="+marks)
		if err := restore.Start(); err != nil {
			t.Fatal(err)
		}
		for range 100 {
			if b, _ := os.ReadFile(marks); string(b) == "held" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		err := serverBucket([]string{"--every", "30s"})

		if err != nil {
			t.Fatal(err)
		}
		waited := restore.Wait()
		if b, _ := os.ReadFile(marks); waited != nil || string(b) != "finished" {
			t.Errorf("the restore ended with %v after %q, want it finished", waited, b)
		}
		if cfg, _ := loadServerConfig(); replicaEvery(cfg) != 30*time.Second {
			t.Errorf("the interval = %s, want 30s", replicaEvery(cfg))
		}
	})

	t.Run("chasen bucket names the apps with an interval of their own", func(t *testing.T) {
		server(t, true)
		for _, name := range []string{"suppyhq", "tools"} {
			if err := saveApp(name, engine.AppConfig{Image: "chasen.invalid/" + name + ":1", Domain: name + ".localhost"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := saveSettings("suppyhq", protocol.Settings{ReplicaEvery: "1m"}); err != nil {
			t.Fatal(err)
		}
		cfg, _ := loadServerConfig()
		cfg.Backup.ReplicaEvery = 30 * time.Minute

		out := ownIntervals(cfg)

		if out != "  suppyhq uploads every 1m: replica_every in its chasen.yml\n" {
			t.Errorf("ownIntervals = %q, want suppyhq and not tools", out)
		}
	})

	t.Run("a server with no bucket has no replica to change", func(t *testing.T) {
		server(t, false)

		err := serverBucket([]string{"--every", "30s"})

		if err == nil || !strings.Contains(err.Error(), "set the bucket first") {
			t.Errorf("err = %v, want to set the bucket first", err)
		}
	})
}

// TestRestoreProcess holds the lock of the replica for 2 seconds, as a
// restore does. It runs only as a process of TestReplicaEvery.
func TestRestoreProcess(t *testing.T) {
	marks := os.Getenv("CHASEN_TEST_RESTORE_MARKS")
	if marks == "" {
		t.Skip("a restore for TestReplicaEvery: only as its process")
	}
	if err := pauseReplica(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(marks, []byte("held"), 0644)
	time.Sleep(2 * time.Second)
	os.WriteFile(marks, []byte("finished"), 0644)
}
