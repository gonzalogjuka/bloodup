package main

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	mtimesName  = ".blood-proof-mtimes"
	maxUnpacked = 4 << 30
	// .NET ticks (100 ns since year 1) at the Unix epoch.
	unixEpochTicks = 621355968000000000
	maxTicks       = 3155378975999999999
)

var proofRE = regexp.MustCompile(`(?i)^share/blood/std-store/k2-std/[0-9a-f]+/proofs/`)

// unpack extracts a Blood release into dir, which must be new.
//
// The precompiled library trusts its proof files only if their timestamps are exact, and ZIP keeps
// two-second ones. The archive carries the real times in .blood-proof-mtimes: one little-endian
// .NET tick count per proof file, in archive order.
func unpack(ctx context.Context, r io.ReaderAt, size int64, dir string) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("opening the archive: %w", err)
	}
	var proofs []string
	var meta *zip.File
	seen := map[string]bool{}
	var total uint64
	for _, f := range zr.File {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := strings.ReplaceAll(f.Name, `\`, "/")
		isDir := strings.HasSuffix(name, "/")
		name = strings.TrimSuffix(name, "/")
		if !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, ":") {
			return fmt.Errorf("refusing unsafe path in the archive: %q", f.Name)
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if isDir {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			continue
		}
		if !f.Mode().IsRegular() {
			return fmt.Errorf("refusing special file in the archive: %q", f.Name)
		}
		if key := strings.ToLower(dest); seen[key] {
			return fmt.Errorf("refusing duplicate path in the archive: %q", f.Name)
		} else {
			seen[key] = true
		}
		if total += f.UncompressedSize64; total > maxUnpacked {
			return errors.New("the archive unpacks to more than 4 GiB")
		}
		if strings.EqualFold(name, mtimesName) {
			meta = f
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := extract(f, dest); err != nil {
			return fmt.Errorf("extracting %s: %w", f.Name, err)
		}
		if proofRE.MatchString(name) {
			proofs = append(proofs, dest)
		}
	}
	if meta == nil {
		if len(proofs) > 0 {
			return fmt.Errorf("the archive has no %s", mtimesName)
		}
		return nil
	}
	return restoreTimes(meta, proofs)
}

func extract(f *zip.File, dest string) error {
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	// archive/zip checks each entry's size and CRC, so io.Copy fails on a mismatch.
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func restoreTimes(meta *zip.File, proofs []string) error {
	if meta.UncompressedSize64 != uint64(8*len(proofs)) {
		return fmt.Errorf("%s does not match the archive's proof files", mtimesName)
	}
	in, err := meta.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	b, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	for i, p := range proofs {
		ticks := int64(binary.LittleEndian.Uint64(b[8*i:]))
		if ticks <= unixEpochTicks || ticks > maxTicks {
			return fmt.Errorf("%s holds an invalid time", mtimesName)
		}
		since := ticks - unixEpochTicks
		t := time.Unix(since/1e7, since%1e7*100)
		if err := os.Chtimes(p, t, t); err != nil {
			return err
		}
	}
	return nil
}
