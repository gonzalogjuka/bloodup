package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type check struct {
	ok           bool
	name, detail string
}

var clangRE = regexp.MustCompile(`clang version (\d+)`)

func (a app) doctor() error {
	checks := append(a.checkBlood(), checkBuildTools()...)
	bad := 0
	for _, c := range checks {
		mark := "ok     "
		if !c.ok {
			mark = "missing"
			bad++
		}
		fmt.Fprintf(a.out, "%s  %s: %s\n", mark, c.name, c.detail)
	}
	if bad > 0 {
		return exitCode(1)
	}
	return nil
}

func (a app) checkBlood() []check {
	def, ok, err := a.store.defaultVersion()
	switch {
	case err != nil:
		return []check{{false, "default version", err.Error()}}
	case !ok:
		return []check{{false, "default version", "none; run: bloodup install"}}
	case !a.store.installed(def):
		return []check{{false, "default version", fmt.Sprintf("%s is not installed any more; run: bloodup install %s", def, def)}}
	}
	out := []check{{true, "default version", def.String()}}
	found, err := exec.LookPath("blood.exe")
	switch {
	case err != nil:
		out = append(out, check{false, "PATH", "blood is not in it; run bloodup setup and open a new terminal"})
	case !samePath(filepath.Dir(found), a.store.defaultBin()):
		out = append(out, check{false, "PATH", fmt.Sprintf("%s runs instead of bloodup's version; remove its folder from PATH", found)})
	default:
		out = append(out, check{true, "PATH", found})
	}
	return out
}

// checkBuildTools looks for what blood build needs. blood check and test --engine vm do without it.
func checkBuildTools() []check {
	clang := findTool("clang.exe", os.Getenv("BLOOD_CC"), llvmDirs())
	c := check{false, "Clang 16 or newer", "not found; run: winget install LLVM.LLVM"}
	if clang != "" {
		out, err := exec.Command(clang, "--version").Output()
		if m := clangRE.FindSubmatch(out); err == nil && m != nil {
			n, _ := strconv.Atoi(string(m[1]))
			c.ok, c.detail = n >= 16, fmt.Sprintf("version %d in %s", n, clang)
		} else {
			c.detail = clang + " does not report a Clang version"
		}
	}
	l := check{false, "lld-link", "not found; it comes with LLVM"}
	if p := findTool("lld-link.exe", "", append([]string{filepath.Dir(clang)}, llvmDirs()...)); p != "" {
		l.ok, l.detail = true, p
	}
	const installVS = "not found; run: winget install Microsoft.VisualStudio.2022.BuildTools, and choose C++ desktop development"
	return []check{c, l,
		globCheck("Visual C++ libraries", installVS, msvcRoots(), `VC\Tools\MSVC\*`, `lib\x64\libcmt.lib`),
		globCheck("Windows SDK", installVS, []string{os.Getenv("ProgramFiles(x86)")}, `Windows Kits\10\Lib\*`, `um\x64\kernel32.lib`),
	}
}

// llvmDirs lists where blood looks for LLVM after PATH.
func llvmDirs() []string {
	dirs := []string{
		filepath.Join(os.Getenv("USERPROFILE"), `scoop\apps\llvm\current\bin`),
		filepath.Join(os.Getenv("ProgramFiles"), `LLVM\bin`),
	}
	for _, vs := range msvcRoots() {
		dirs = append(dirs, filepath.Join(vs, `VC\Tools\Llvm\x64\bin`))
	}
	return append(dirs, filepath.Join(os.Getenv("ProgramFiles(x86)"), `LLVM\bin`))
}

func findTool(name, override string, dirs []string) string {
	if override != "" {
		if p, err := exec.LookPath(override); err == nil {
			return p
		}
		return ""
	}
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), dirs...) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); filepath.IsAbs(dir) && err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

func msvcRoots() []string {
	vswhere := filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft Visual Studio", "Installer", "vswhere.exe")
	out, err := exec.Command(vswhere, "-products", "*", "-property", "installationPath", "-utf8").Output()
	if err != nil {
		return nil
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\r' || r == '\n' })
}

// globCheck looks for file under every folder matching pattern. Only the folder is a pattern:
// Glob compares names case-sensitively, and the SDK really ships "kernel32.Lib".
func globCheck(name, missing string, roots []string, pattern, file string) check {
	for _, r := range roots {
		if r == "" {
			continue
		}
		dirs, _ := filepath.Glob(filepath.Join(globEscape(r), pattern))
		for _, dir := range slices.Backward(dirs) {
			if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
				return check{true, name, dir}
			}
		}
	}
	return check{false, name, missing}
}
