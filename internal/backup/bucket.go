package backup

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Bucket stores backups. Put must not leave a partial object behind when the
// reader fails.
type Bucket interface {
	Put(ctx context.Context, key string, r io.Reader) (int64, error)
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	List(ctx context.Context) ([]Backup, error)
	Delete(ctx context.Context, key string) error
}

// Kinds of backup.
const (
	KindVolume = "volume"
	KindMaster = "master"
)

// Backup is one stored copy.
type Backup struct {
	Node, Kind, Name string
	Time             time.Time
	Size             int64
}

const (
	suffix     = ".tar.zst.age"
	timeFormat = "20060102T150405Z"
)

// Key is the object's name below the prefix.
func (b Backup) Key() string {
	return strings.Join([]string{b.Node, b.Kind, b.Name, b.Time.UTC().Format(timeFormat) + suffix}, "/")
}

func parseKey(key string) (Backup, bool) {
	p := strings.Split(key, "/")
	if len(p) != 4 || (p[1] != KindVolume && p[1] != KindMaster) {
		return Backup{}, false
	}
	stamp, ok := strings.CutSuffix(p[3], suffix)
	t, err := time.Parse(timeFormat, stamp)
	return Backup{Node: p[0], Kind: p[1], Name: p[2], Time: t}, ok && err == nil
}

// partSize bounds the memory an upload takes; 10,000 parts make 320 GiB the
// largest backup.
const partSize = 32 << 20

type s3 struct {
	c              *minio.Client
	bucket, prefix string
}

// OpenBucket connects to the configured bucket.
func OpenBucket(c Config) (Bucket, error) {
	region := c.Region
	if region == "" {
		region = "us-east-1" // what S3-compatible servers without regions accept
	}
	mc, err := minio.New(c.Endpoint.Host, &minio.Options{Creds: credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""),
		Secure: c.Endpoint.Scheme == "https", Region: region})
	if err != nil {
		return nil, err
	}
	prefix := c.Prefix
	if prefix != "" {
		prefix += "/"
	}
	return &s3{c: mc, bucket: c.Bucket, prefix: prefix}, nil
}

func (s *s3) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	info, err := s.c.PutObject(ctx, s.bucket, s.prefix+key, r, -1, minio.PutObjectOptions{PartSize: partSize, ContentType: "application/octet-stream"})
	return info.Size, err
}

func (s *s3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.c.GetObject(ctx, s.bucket, s.prefix+key, minio.GetObjectOptions{})
}

func (s *s3) Delete(ctx context.Context, key string) error {
	return s.c.RemoveObject(ctx, s.bucket, s.prefix+key, minio.RemoveObjectOptions{})
}

// List returns every backup below the prefix, newest first.
func (s *s3) List(ctx context.Context) ([]Backup, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out []Backup
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, fmt.Errorf("list bucket %s: %w", s.bucket, o.Err)
		}
		if b, ok := parseKey(strings.TrimPrefix(o.Key, s.prefix)); ok {
			b.Size = o.Size
			out = append(out, b)
		}
	}
	slices.SortStableFunc(out, func(a, b Backup) int { return b.Time.Compare(a.Time) })
	return out, nil
}

// How many copies are kept: the newest of each of the last days and weeks
// that have one. Days without a backup do not count, so copies do not run out
// while backups fail. All copies of the last two days stay as well: one made
// after data went bad must not push out the good one made hours before.
const (
	keepAll   = 48 * time.Hour
	keepDays  = 7
	keepWeeks = 4
)

// expired picks the copies of one item to delete, given newest first.
func expired(bs []Backup) []Backup {
	days, weeks := map[string]bool{}, map[string]bool{}
	var out []Backup
	for _, b := range bs {
		t := b.Time.UTC()
		y, w := t.ISOWeek()
		day, week := t.Format(time.DateOnly), fmt.Sprint(y, "-", w)
		keep := bs[0].Time.Sub(t) < keepAll
		if !days[day] && len(days) < keepDays {
			days[day], keep = true, true
		}
		if !weeks[week] && len(weeks) < keepWeeks {
			weeks[week], keep = true, true
		}
		if !keep {
			out = append(out, b)
		}
	}
	return out
}
