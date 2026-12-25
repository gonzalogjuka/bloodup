package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const stagePrefix = ".bloodup-"

// store is the toolchain folder that blood itself reads: <root>\toolchains\vX.Y.Z\bin\blood.exe.
// <root>\default is a junction to the default version, so PATH never has to change again.
type store struct{ root string }

func defaultStore() (store, error) {
	if home := os.Getenv("BLOODUP_HOME"); home != "" {
		if !filepath.IsAbs(home) {
			return store{}, errors.New("BLOODUP_HOME must be a full path")
		}
		return store{filepath.Clean(home)}, nil
	}
	base := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(base) {
		return store{}, errors.New("LOCALAPPDATA is not set to a full path")
	}
	return store{filepath.Join(base, "Blood")}, nil
}

func (s store) toolchains() string { return filepath.Join(s.root, "toolchains") }
func (s store) dir(v version) string {
	return filepath.Join(s.toolchains(), "v"+v.String())
}
func (s store) exe(v version) string { return filepath.Join(s.dir(v), "bin", "blood.exe") }
func (s store) link() string         { return filepath.Join(s.root, "default") }
func (s store) defaultBin() string   { return filepath.Join(s.link(), "bin") }

func complete(dir string) bool {
	if fi, err := os.Lstat(filepath.Join(dir, "bin", "blood.exe")); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	// install.ps1 names the library folder std-store-<version>-<hash>; the archive, std-store.
	m, _ := filepath.Glob(filepath.Join(globEscape(dir), "share", "blood", "std-store*", "sysroot.k2"))
	return len(m) > 0
}

// globEscape protects the folder part of a pattern. Windows has no escape character in
// filepath.Match, but a class of one character matches itself.
func globEscape(p string) string { return strings.ReplaceAll(p, "[", "[[]") }

func (s store) installed(v version) bool { return complete(s.dir(v)) }

func (s store) list() ([]version, error) {
	es, err := os.ReadDir(s.toolchains())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []version
	for _, e := range es {
		name, ok := strings.CutPrefix(e.Name(), "v")
		if !ok {
			continue
		}
		if v, err := parseVersion(name); err == nil && s.installed(v) {
			out = append(out, v)
		}
	}
	slices.SortFunc(out, newestFirst)
	return out, nil
}

// sweep removes what a killed bloodup left behind. The caller holds the lock, so nobody uses it.
func (s store) sweep() {
	es, _ := os.ReadDir(s.toolchains())
	for _, e := range es {
		if strings.HasPrefix(e.Name(), stagePrefix) {
			removeTree(filepath.Join(s.toolchains(), e.Name()))
		}
	}
}

// install prepares v in a private folder and renames it into place, so blood never sees half of it.
func (s store) install(ctx context.Context, r releases, v version) error {
	s.sweep()
	if _, err := os.Lstat(s.dir(v)); err == nil {
		return fmt.Errorf("%s exists but is incomplete; remove it and try again", s.dir(v))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(s.toolchains(), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(s.toolchains(), stagePrefix)
	if err != nil {
		return err
	}
	defer removeTree(stage)

	zipFile, err := os.Create(filepath.Join(stage, "blood.zip"))
	if err != nil {
		return err
	}
	defer zipFile.Close()
	if err := r.fetch(ctx, v, zipFile); err != nil {
		return err
	}
	fi, err := zipFile.Stat()
	if err != nil {
		return err
	}
	// Unpack from the handle that was checked, not from the path.
	tree := filepath.Join(stage, "tree")
	if err := unpack(ctx, zipFile, fi.Size(), tree); err != nil {
		return err
	}
	if !complete(tree) {
		return errors.New("the archive does not hold blood.exe and its standard library")
	}
	if err := smokeTest(filepath.Join(tree, "bin", "blood.exe"), v); err != nil {
		return err
	}
	return rename(tree, s.dir(v))
}

func smokeTest(exe string, v version) error {
	cmd := exec.Command(exe, "--version")
	cmd.Dir = filepath.Dir(exe)
	cmd.Env = append(cleanEnv(os.Environ()), "BLOOD_TOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("the downloaded blood.exe does not run here: %w\n%s", err, out)
	}
	if f := strings.Fields(string(out)); len(f) < 2 || f[0] != "blood" || f[1] != v.String() {
		return fmt.Errorf("expected Blood %s, but the download says %q", v, strings.TrimSpace(string(out)))
	}
	return nil
}

// uninstall renames first: Windows refuses that while the version is running, and nothing is lost.
func (s store) uninstall(v version) error {
	trash, err := os.MkdirTemp(s.toolchains(), stagePrefix)
	if err != nil {
		return err
	}
	defer removeTree(trash)
	if err := rename(s.dir(v), filepath.Join(trash, "old")); err != nil {
		return fmt.Errorf("Blood %s may be running; close it and try again: %w", v, err)
	}
	return removeTree(trash)
}

// defaultVersion reads the junction. ok is false when no default is set.
func (s store) defaultVersion() (v version, ok bool, err error) {
	if _, err := os.Lstat(s.link()); errors.Is(err, fs.ErrNotExist) {
		return v, false, nil
	}
	target, err := os.Readlink(s.link())
	if err != nil {
		return v, false, fmt.Errorf("%s is not a link made by bloodup: %w", s.link(), err)
	}
	name, _ := strings.CutPrefix(filepath.Base(target), "v")
	if v, err = parseVersion(name); err != nil || !strings.EqualFold(filepath.Clean(target), s.dir(v)) {
		return v, false, fmt.Errorf("%s points outside bloodup's versions: %s", s.link(), target)
	}
	return v, true, nil
}

func (s store) setDefault(v version) error {
	_, exists, err := s.defaultVersion()
	if err != nil {
		return err // not ours: leave it alone
	}
	if exists {
		// Repointing in place never leaves a moment without a default.
		return pointJunction(s.link(), s.dir(v))
	}
	next := filepath.Join(s.root, ".default-next")
	// Left by a killed bloodup. os.Remove deletes a junction, never what it points to.
	os.Remove(next)
	if err := makeJunction(next, s.dir(v)); err != nil {
		return err
	}
	if err := rename(next, s.link()); err != nil {
		return errors.Join(err, os.Remove(next))
	}
	return nil
}
