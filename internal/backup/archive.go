package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

// GNU tar keeps what a volume needs: numeric owners (shifted by the user
// namespace), modes, links, sparse files, xattrs, and ACLs.
var tarKeep = []string{"--numeric-owner", "--xattrs", "--xattrs-include=*", "--acls"}

// pack writes dir to w as an encrypted, compressed tar.
func pack(ctx context.Context, dir string, to []age.Recipient, w io.Writer) error {
	enc, err := age.Encrypt(w, to...)
	if err != nil {
		return err
	}
	z, err := zstd.NewWriter(enc, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	if err := tar(ctx, nil, z, append([]string{"--create", "--file=-", "--sparse", "--directory=" + dir}, append(tarKeep, ".")...)); err != nil {
		z.Close()
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return enc.Close()
}

// unpack is the reverse of pack, into the existing dir. It fails on a
// truncated or changed archive.
func unpack(ctx context.Context, r io.Reader, ids []age.Identity, dir string) error {
	dec, err := age.Decrypt(r, ids...)
	if err != nil {
		return fmt.Errorf("open the backup: %w", err)
	}
	z, err := zstd.NewReader(dec, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer z.Close()
	if err := tar(ctx, z, nil, append([]string{"--extract", "--file=-", "--same-owner", "--same-permissions", "--directory=" + dir}, tarKeep...)); err != nil {
		return err
	}
	// tar stops at its end mark: read on, so that a cut-off tail is noticed.
	_, err = io.Copy(io.Discard, z)
	return err
}

func tar(ctx context.Context, in io.Reader, out io.Writer, args []string) error {
	var msg bytes.Buffer
	c := exec.CommandContext(ctx, "tar", args...)
	c.Stdin, c.Stdout, c.Stderr = in, out, &msg
	if err := c.Run(); err != nil {
		return fmt.Errorf("tar: %w: %s", err, strings.TrimSpace(msg.String()))
	}
	return nil
}
