package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/backup"
	"github.com/savana-id/kontiner/internal/volume"
	"github.com/savana-id/kontiner/internal/worker"
)

type fakeBucket map[backup.Backup][]byte

func (f fakeBucket) Put(_ context.Context, key string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	p := strings.Split(key, "/")
	at, err := time.Parse("20060102T150405Z", strings.TrimSuffix(p[3], ".tar.zst.age"))
	f[backup.Backup{Node: p[0], Kind: p[1], Name: p[2], Time: at}] = b
	return int64(len(b)), err
}
func (f fakeBucket) Get(_ context.Context, key string) (io.ReadCloser, error) {
	for b, raw := range f {
		if b.Key() == key {
			return io.NopCloser(bytes.NewReader(raw)), nil
		}
	}
	return nil, os.ErrNotExist
}
func (f fakeBucket) Delete(context.Context, string) error { return nil }
func (f fakeBucket) List(context.Context) (out []backup.Backup, _ error) {
	for b := range f {
		out = append(out, b)
	}
	return out, nil
}

func TestBackupCommand(t *testing.T) {
	e := startAPI(t)
	_, data := joinWorker(t, e, "w1")
	conf, units, fake := t.TempDir(), t.TempDir(), fakeBucket{}
	var calls []string
	defer func(c, u string, o func(backup.Config) (backup.Bucket, error), s func(io.Writer, ...string) error) {
		backupConfDir, backupUnitDir, openBucket, systemctl, backupNeedsBtrfs = c, u, o, s, true
	}(backupConfDir, backupUnitDir, openBucket, systemctl)
	backupConfDir, backupUnitDir, backupNeedsBtrfs = conf, units, false
	openBucket = func(backup.Config) (backup.Bucket, error) { return fake, nil }
	systemctl = func(_ io.Writer, args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil }

	key := filepath.Join(conf, "key")
	code, out, stderr := run("backup", "keygen", "--out", key)
	pub := regexp.MustCompile(`age1[a-z0-9]+`).FindString(out)
	if fi, err := os.Stat(key); code != 0 || pub == "" || err != nil || fi.Mode().Perm() != 0o600 || strings.Contains(out, "AGE-SECRET-KEY") {
		t.Fatalf("keygen: %d %s %s", code, out, stderr)
	}
	if code, _, _ := run("backup", "keygen", "--out", key); code == 0 {
		t.Error("keygen replaced a key")
	}
	os.WriteFile(filepath.Join(conf, "master.env"), []byte("KONTINER_MASTER_DATA_DIR="+t.TempDir()+"\n"), 0o644)
	os.WriteFile(filepath.Join(conf, "worker.env"), []byte("KONTINER_WORKER_DATA_DIR="+data+"\n"), 0o644)
	os.WriteFile(filepath.Join(conf, "backup.env"), []byte("KONTINER_BACKUP_ENDPOINT=https://s3.example.com\nKONTINER_BACKUP_BUCKET=b\n"+
		"KONTINER_BACKUP_ACCESS_KEY_ID=i\nKONTINER_BACKUP_SECRET_ACCESS_KEY=k\nKONTINER_BACKUP_PUBLIC_KEY="+pub+"\n"), 0o600)
	vols := worker.NewLayout(data).Volumes
	os.MkdirAll(vols, 0o700)
	st := volume.NewStore(vols, volume.DirSubvolumer{})
	if _, err := st.Create(context.Background(), "db", "w1"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(st.Path("db"), "f"), []byte("hello"), 0o600)

	if code, out, stderr := run("backup", "list"); code != 0 || !strings.Contains(out, "Never backed up") {
		t.Errorf("list before: %d %s %s", code, out, stderr)
	}
	if code, _, stderr := run("backup", "enable"); code != 0 || len(calls) != 2 || calls[1] != "enable --now kontiner-backup.timer" {
		t.Errorf("enable: %d %s %v", code, stderr, calls)
	}
	if _, err := os.Stat(filepath.Join(units, "kontiner-backup.timer")); err != nil {
		t.Error(err)
	}
	if code, out, stderr := run("backup", "run"); code != 0 || len(fake) != 1 {
		t.Fatalf("run: %d %s %s", code, out, stderr)
	}
	if code, out, _ := run("backup", "list"); code != 0 || !strings.Contains(out, "OK") || strings.Contains(out, "Never") {
		t.Errorf("list after: %d %s", code, out)
	}
	for _, args := range [][]string{{"restore", "db", "--identity", key}, {"restore", "db", "--as", "x"}, {"restore", "--master", "--identity", key}, {"run", "x"}, {"nope"}} {
		if code, _, _ := run(append([]string{"backup"}, args...)...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, out, stderr := run("backup", "restore", "db", "--as", "db-new", "--identity", key); code != 0 {
		t.Fatalf("restore: %d %s %s", code, out, stderr)
	}
	if raw, _ := os.ReadFile(filepath.Join(st.Path("db-new"), "f")); string(raw) != "hello" {
		t.Errorf("restored %q", raw)
	}
}
