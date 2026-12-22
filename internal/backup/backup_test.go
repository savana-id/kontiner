package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/savana-id/kontiner/internal/volume"
)

// memBucket keeps objects in memory. Like S3, it stores nothing when the
// reader fails.
type memBucket map[string][]byte

func (m memBucket) Put(_ context.Context, key string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m[key] = b
	return int64(len(b)), nil
}
func (m memBucket) Get(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m[key])), nil
}
func (m memBucket) Delete(_ context.Context, key string) error { delete(m, key); return nil }
func (m memBucket) List(context.Context) ([]Backup, error) {
	var out []Backup
	for k, v := range m {
		if b, ok := parseKey(k); ok {
			b.Size = int64(len(v))
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b Backup) int { return b.Time.Compare(a.Time) })
	return out, nil
}

func newNode(t *testing.T, name string, bk Bucket, now *time.Time) *Node {
	t.Helper()
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "volumes"), 0o700)
	return &Node{Name: name, Bucket: bk, Volumes: volume.NewStore(filepath.Join(root, "volumes"), volume.DirSubvolumer{}),
		Snap: volume.DirSnapshotter{}, Work: filepath.Join(root, "backup"), Now: func() time.Time { return *now }, Log: io.Discard}
}

func TestVolumeRoundTrip(t *testing.T) {
	ctx := context.Background()
	key, _ := age.GenerateX25519Identity()
	other, _ := age.GenerateX25519Identity()
	to := []age.Recipient{key.Recipient()}
	bk, now := memBucket{}, time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC)
	n := newNode(t, "w1", bk, &now)
	for _, v := range []string{"db", "cache"} {
		if _, err := n.Volumes.Create(ctx, v, "w1"); err != nil {
			t.Fatal(err)
		}
	}
	src := n.Volumes.Path("db")
	os.MkdirAll(filepath.Join(src, "base"), 0o750)
	os.WriteFile(filepath.Join(src, "base", "table"), []byte("customer data"), 0o640)
	os.Symlink("base/table", filepath.Join(src, "link"))
	if err := n.BackupVolumes(ctx, to, []string{"cache"}); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Collect(maps.Keys(bk)); len(keys) != 1 || keys[0] != "w1/volume/db/20261201T023000Z.tar.zst.age" {
		t.Fatalf("objects: %v", keys)
	}
	if left, _ := filepath.Glob(filepath.Join(n.Work, "*")); len(left) != 1 { // the lock
		t.Errorf("left behind: %v", left)
	}

	b, err := Find(ctx, bk, "w1", KindVolume, "db", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ids := []age.Identity{key}
	if err := n.RestoreVolume(ctx, b, "db", ids); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("restore over a live volume: %v", err)
	}
	if err := n.RestoreVolume(ctx, b, "db-restored", ids); err != nil {
		t.Fatal(err)
	}
	got := n.Volumes.Path("db-restored")
	raw, _ := os.ReadFile(filepath.Join(got, "link"))
	fi, err := os.Stat(filepath.Join(got, "base", "table"))
	if string(raw) != "customer data" || err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("restored %q, %v %v", raw, fi, err)
	}
	v, _ := n.Volumes.Get("db-restored")
	old, _ := n.Volumes.Get("db")
	if v.Name != "db-restored" || v.ID == old.ID || v.Generation != 1 {
		t.Errorf("metadata: %+v", v)
	}

	// A wrong key, a cut-off object, and a changed one leave no volume.
	whole := bk[b.Key()]
	changed := bytes.Clone(whole)
	changed[len(changed)-1] ^= 1
	for what, try := range map[string]struct {
		data []byte
		id   age.Identity
	}{"wrong key": {whole, other}, "cut off": {whole[:len(whole)-20], key}, "changed": {changed, key}} {
		bk[b.Key()] = try.data
		if err := n.RestoreVolume(ctx, b, "bad", []age.Identity{try.id}); err == nil {
			t.Errorf("%s: restored", what)
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(got)), "*bad*")); n.Volumes.Exists("bad") || len(left) > 0 {
			t.Errorf("%s: left behind %v", what, left)
		}
	}
	bk[b.Key()] = whole

	// Another node takes it under a new name only.
	w2 := newNode(t, "w2", bk, &now)
	if err := w2.RestoreVolume(ctx, b, "db", ids); err == nil || !strings.Contains(err.Error(), "--as") {
		t.Errorf("same name on another node: %v", err)
	}
	if err := w2.RestoreVolume(ctx, b, "db2", ids); err != nil {
		t.Error(err)
	}
}

// A moved volume that is restored under its own name keeps the generation the
// master recorded, or reconciliation would treat it as a stale copy.
func TestRestoreKeepsGeneration(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	n := newNode(t, "w1", memBucket{}, &now)
	fill := func(string) (volume.Volume, error) { return volume.Volume{Name: "db", Generation: 4}, nil }
	for name, want := range map[string]uint64{"db": 4, "db-new": 1} {
		if err := n.Volumes.Restore(ctx, name, "w1", fill); err != nil {
			t.Fatal(err)
		}
		if v, _ := n.Volumes.Get(name); v.Generation != want {
			t.Errorf("%s: generation %d, want %d", name, v.Generation, want)
		}
	}
}

type failSnap struct{ volume.DirSnapshotter }

func (f failSnap) Snapshot(ctx context.Context, src, dst string) error {
	if strings.Contains(src, "bad") {
		return errors.New("no space")
	}
	return f.DirSnapshotter.Snapshot(ctx, src, dst)
}

func TestOneFailureDoesNotStopTheOthers(t *testing.T) {
	ctx := context.Background()
	key, _ := age.GenerateX25519Identity()
	bk, now := memBucket{}, time.Now()
	n := newNode(t, "w1", bk, &now)
	n.Snap = failSnap{}
	n.Volumes.Create(ctx, "bad", "w1")
	n.Volumes.Create(ctx, "good", "w1")
	err := n.BackupVolumes(ctx, []age.Recipient{key.Recipient()}, nil)
	if err == nil || !strings.Contains(err.Error(), "volume bad: snapshot: no space") || len(bk) != 1 {
		t.Errorf("error %v, objects %d", err, len(bk))
	}
	// A failed pack must not become an object.
	if err := n.Upload(ctx, Backup{Node: "w1", Kind: KindVolume, Name: "x", Time: now}, "/does/not/exist", []age.Recipient{key.Recipient()}); err == nil || len(bk) != 1 {
		t.Errorf("failed pack: %v, objects %d", err, len(bk))
	}
	unlock, _ := n.lock()
	defer unlock()
	if err := n.BackupVolumes(ctx, nil, nil); err == nil || !strings.Contains(err.Error(), "another backup") {
		t.Errorf("second run: %v", err)
	}
}

func TestExpired(t *testing.T) {
	start := time.Date(2026, 12, 31, 2, 30, 0, 0, time.UTC)
	daily := func(days int) (out []Backup) {
		for i := range days {
			out = append(out, Backup{Time: start.AddDate(0, 0, -i)})
		}
		return
	}
	// After 60 daily runs with cleanup each time: 7 days plus the older
	// weeks' newest.
	var kept []Backup
	for i := 59; i >= 0; i-- {
		kept = append([]Backup{{Time: start.AddDate(0, 0, -i)}}, kept...)
		gone := expired(kept)
		kept = slices.DeleteFunc(kept, func(b Backup) bool { return slices.Contains(gone, b) })
	}
	if len(kept) < 9 || len(kept) > 10 || !kept[0].Time.Equal(start) || start.Sub(kept[len(kept)-1].Time) < 18*24*time.Hour {
		t.Errorf("kept %d: %v", len(kept), kept)
	}
	if gone := expired(daily(7)); len(gone) != 0 {
		t.Errorf("a week of copies: deleted %v", gone)
	}
	twice := []Backup{{Time: start.Add(time.Hour)}, {Time: start}}
	if gone := expired(twice); len(gone) != 0 {
		t.Errorf("two today: deleted %v", gone)
	}
	later := append([]Backup{{Time: start.AddDate(0, 0, 3)}}, twice...)
	if gone := expired(later); len(gone) != 1 || !gone[0].Time.Equal(start) {
		t.Errorf("two on an earlier day: deleted %v", gone)
	}
	// Old copies stay when nothing newer was made.
	if gone := expired([]Backup{{Time: start.AddDate(-1, 0, 0)}}); len(gone) != 0 {
		t.Error("the only copy was deleted")
	}
}

func TestLoadConfig(t *testing.T) {
	key, _ := age.GenerateX25519Identity()
	good := "# bucket\nKONTINER_BACKUP_ENDPOINT=https://s3.example.com\nKONTINER_BACKUP_BUCKET=b\nKONTINER_BACKUP_ACCESS_KEY_ID=id\n" +
		"KONTINER_BACKUP_SECRET_ACCESS_KEY='s3cret'\nKONTINER_BACKUP_SKIP=loki-data prometheus-data\nKONTINER_BACKUP_PUBLIC_KEY="
	file := filepath.Join(t.TempDir(), "backup.env")
	load := func(text string, mode os.FileMode) (Config, error) {
		os.WriteFile(file, []byte(text), 0o600)
		os.Chmod(file, mode)
		return LoadConfig(file)
	}
	c, err := load(good+key.Recipient().String(), 0o600)
	if err != nil || c.SecretKey != "s3cret" || len(c.Skip) != 2 || len(c.Recipients) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := load(good+key.Recipient().String(), 0o644); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("readable by others: %v", err)
	}
	if _, err := load(good+key.String(), 0o600); err == nil || strings.Contains(err.Error(), key.String()) {
		t.Errorf("private key given: %v", err)
	}
	if _, err := load(good+key.Recipient().String()+"\nKONTINER_BACKUP_BUKET=x", 0o600); err == nil || !strings.Contains(err.Error(), "BUKET") {
		t.Errorf("misspelled setting: %v", err)
	}
}
