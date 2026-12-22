// Package backup copies a node's volumes and the master's state to an
// S3-compatible bucket, encrypted, and brings them back.
//
// One backup is one object: an age-encrypted, zstd-compressed tar. Nodes hold
// the public key only, so without Kontiner it can be opened with
// `age -d -i KEY FILE | zstd -d | tar x`.
package backup

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"filippo.io/age"
)

// Config is /etc/kontiner/backup.env.
type Config struct {
	Endpoint   *url.URL
	Region     string
	Bucket     string
	Prefix     string
	AccessKey  string
	SecretKey  string
	Recipients []age.Recipient
	Skip       []string // volumes not to back up
}

var prefixRE = regexp.MustCompile(`^[A-Za-z0-9._/-]*$`)

// LoadConfig reads the settings. The file holds the bucket's secret key, so
// others must not be able to read it.
func LoadConfig(file string) (Config, error) {
	fi, err := os.Stat(file)
	if err != nil {
		return Config{}, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return Config{}, fmt.Errorf("%s is readable by others (mode %04o): run chmod 600 %s", file, fi.Mode().Perm(), file)
	}
	env, err := ReadEnv(file)
	if err != nil {
		return Config{}, err
	}
	get := func(k string) string {
		v := env["KONTINER_BACKUP_"+k]
		delete(env, "KONTINER_BACKUP_"+k)
		return v
	}
	c := Config{Region: get("REGION"), Bucket: get("BUCKET"), Prefix: strings.Trim(get("PREFIX"), "/"),
		AccessKey: get("ACCESS_KEY_ID"), SecretKey: get("SECRET_ACCESS_KEY"), Skip: strings.Fields(get("SKIP"))}
	endpoint, recipients := get("ENDPOINT"), strings.Fields(get("PUBLIC_KEY"))
	var errs []error
	for k := range env {
		errs = append(errs, fmt.Errorf("unknown setting %s", k))
	}
	c.Endpoint, err = url.Parse(endpoint)
	if err != nil || c.Endpoint.Host == "" || (c.Endpoint.Scheme != "https" && c.Endpoint.Scheme != "http") || strings.Trim(c.Endpoint.Path, "/") != "" {
		errs = append(errs, errors.New("KONTINER_BACKUP_ENDPOINT must be a URL without a path, such as https://s3.example.com"))
	}
	for k, v := range map[string]string{"BUCKET": c.Bucket, "ACCESS_KEY_ID": c.AccessKey, "SECRET_ACCESS_KEY": c.SecretKey} {
		if v == "" {
			errs = append(errs, fmt.Errorf("KONTINER_BACKUP_%s is not set", k))
		}
	}
	if !prefixRE.MatchString(c.Prefix) || (c.Prefix != "" && path.Clean(c.Prefix) != c.Prefix) {
		errs = append(errs, errors.New("KONTINER_BACKUP_PREFIX may use letters, digits, and . _ - /"))
	}
	if len(recipients) == 0 {
		errs = append(errs, errors.New("KONTINER_BACKUP_PUBLIC_KEY is not set: make one with kt backup keygen"))
	}
	for _, s := range recipients {
		// Never echo the value: it may be the private key by mistake.
		r, err := age.ParseX25519Recipient(s)
		if err != nil {
			errs = append(errs, errors.New("KONTINER_BACKUP_PUBLIC_KEY is not a public key (age1...)"))
			continue
		}
		c.Recipients = append(c.Recipients, r)
	}
	if len(errs) > 0 {
		slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
		return Config{}, fmt.Errorf("%s: %w", file, errors.Join(errs...))
	}
	return c, nil
}

// ReadEnv reads a systemd EnvironmentFile of plain KEY=VALUE lines.
func ReadEnv(file string) (map[string]string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		env[strings.TrimSpace(k)] = v
	}
	return env, nil
}
