package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
)

// The test binary doubles as the fake blood.exe inside test archives.
func TestMain(m *testing.M) {
	exe, _ := os.Executable()
	if strings.EqualFold(filepath.Base(exe), "blood.exe") {
		os.Exit(fakeBlood(exe, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeBlood(exe string, args []string) int {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(exe), "version.txt"))
	switch strings.Join(args, " ") {
	case "--version":
		fmt.Printf("blood %s (#test)\n", b)
	case "exit 7":
		return 7
	case "guide list": // like blood: refuse pins older than itself
		man, _ := os.ReadFile("package.blood")
		if !bytes.Contains(man, b) {
			fmt.Println("older than the minimum allowed checkout pin")
			return 2
		}
	default:
		fmt.Printf("%s ran %v with BLOOD_TOOLCHAIN=%s\n", b, args, os.Getenv("BLOOD_TOOLCHAIN"))
	}
	return 0
}

var proofTime = time.Date(2026, 12, 25, 8, 0, 1, 123456700, time.UTC)

type entry struct {
	name string
	data []byte
}

func ticks(t time.Time) []byte {
	return binary.LittleEndian.AppendUint64(nil, uint64(t.UnixNano()/100+unixEpochTicks))
}

func goodEntries(t *testing.T, v string) []entry {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	return []entry{
		{"bin/blood.exe", self},
		{"bin/version.txt", []byte(v)},
		{"share/blood/std-store/sysroot.k2", []byte("k2")},
		{"share/blood/std-store/k2-std/ab12/proofs/p1", []byte("one")},
		{"share/blood/std-store/k2-std/ab12/proofs/p2", []byte("two")},
		{mtimesName, append(ticks(proofTime), ticks(proofTime.Add(time.Hour))...)},
	}
}

func makeZip(t *testing.T, es []entry) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range es {
		f, err := w.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		f.Write(e.data)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// newApp serves the given archives as releases and stores versions in a temporary folder.
func newApp(t *testing.T, archives map[string][]byte, badSum bool) (app, *bytes.Buffer) {
	t.Setenv("BLOOD_OFFLINE", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/releases" {
			var rels []string
			for v := range archives {
				rels = append(rels, fmt.Sprintf(`{"tag_name":"v%s","assets":[{"name":"blood-%s-windows-x86_64.zip"}]}`, v, v))
			}
			rels = append(rels, `{"tag_name":"v9.0.0","assets":[]}`,
				`{"tag_name":"v9.0.1","prerelease":true,"assets":[{"name":"blood-9.0.1-windows-x86_64.zip"}]}`)
			fmt.Fprintf(w, "[%s]", strings.Join(rels, ","))
			return
		}
		for v, b := range archives {
			name := "blood-" + v + "-windows-x86_64.zip"
			switch r.URL.Path {
			case "/o/r/releases/download/v" + v + "/" + name:
				w.Write(b)
				return
			case "/o/r/releases/download/v" + v + "/SHA256SUMS.txt":
				sum := sha256.Sum256(b)
				if badSum {
					sum[0]++
				}
				fmt.Fprintf(w, "%x  other.zip\n%x  %s\n", sha256.Sum256(nil), sum, name)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	out := &bytes.Buffer{}
	return app{
		// Brackets and spaces are legal in Windows user names.
		ctx:      t.Context(),
		store:    store{filepath.Join(t.TempDir(), "a [b] c", "Blood")},
		releases: releases{api: srv.URL, web: srv.URL, repo: "o/r", client: srv.Client(), idle: 10 * time.Second},
		out:      out, err: io.Discard,
	}, out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Fatalf("got error %v, want one containing %q", err, text)
	}
}

func noLeftovers(t *testing.T, s store) {
	t.Helper()
	for _, dir := range []string{s.root, s.toolchains()} {
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			if strings.HasPrefix(e.Name(), ".") {
				t.Errorf("left %s behind", filepath.Join(dir, e.Name()))
			}
		}
	}
}

func TestLifecycle(t *testing.T) {
	a, out := newApp(t, map[string][]byte{
		"0.0.9":  makeZip(t, goodEntries(t, "0.0.9")),
		"0.0.10": makeZip(t, goodEntries(t, "0.0.10")),
	}, false)

	must(t, a.run([]string{"install", "0.0.9"}))
	if v, ok, err := a.store.defaultVersion(); err != nil || !ok || v.String() != "0.0.9" {
		t.Fatalf("first install is not the default: %v %v %v", v, ok, err)
	}
	must(t, a.run([]string{"install"})) // latest: 0.0.10, not 9.0.x, and not 0.0.9
	out.Reset()
	must(t, a.run([]string{"list"}))
	if out.String() != "0.0.10\n0.0.9 (default)\n" {
		t.Fatalf("list printed %q", out)
	}

	proof := filepath.Join(a.store.dir(version{0, 0, 9}), `share\blood\std-store\k2-std\ab12\proofs\p2`)
	fi, err := os.Stat(proof)
	must(t, err)
	if want := proofTime.Add(time.Hour); !fi.ModTime().Equal(want) {
		t.Errorf("proof time is %v, want %v", fi.ModTime().UTC(), want)
	}

	wantErr(t, a.run([]string{"uninstall", "0.0.9"}), "is the default")
	must(t, a.run([]string{"update"}))
	if v, _, _ := a.store.defaultVersion(); v.String() != "0.0.10" {
		t.Fatalf("update left the default at %v", v)
	}
	if b, err := os.ReadFile(filepath.Join(a.store.defaultBin(), "version.txt")); err != nil || string(b) != "0.0.10" {
		t.Fatalf("default folder holds %q, %v", b, err)
	}
	must(t, a.run([]string{"uninstall", "0.0.9"}))
	if a.store.installed(version{0, 0, 9}) || !a.store.installed(version{0, 0, 10}) {
		t.Fatal("uninstall removed the wrong version")
	}
	noLeftovers(t, a.store)
}

func TestRunAndUse(t *testing.T) {
	a, out := newApp(t, map[string][]byte{
		"0.0.1": makeZip(t, goodEntries(t, "0.0.1")),
		"0.0.2": makeZip(t, goodEntries(t, "0.0.2")),
	}, false)
	must(t, a.run([]string{"install", "0.0.2"}))
	wantErr(t, a.run([]string{"use", "0.0.1"}), "not installed")
	must(t, a.run([]string{"install", "0.0.1"}))

	t.Setenv("BLOOD_TOOLCHAIN", "local")
	out.Reset()
	must(t, a.run([]string{"run", "0.0.1", "check", "--json"}))
	if want := "0.0.1 ran [check --json] with BLOOD_TOOLCHAIN=0.0.1\n"; out.String() != want {
		t.Fatalf("run printed %q", out)
	}
	if err := a.run([]string{"run", "0.0.1", "exit", "7"}); err != exitCode(7) {
		t.Fatalf("run returned %v, want exit code 7", err)
	}
	wantErr(t, a.run([]string{"use", "0.0.1"}), "minimum allowed checkout pin")
	out.Reset()
	must(t, a.run([]string{"use", "0.0.2"}))
	if !strings.Contains(out.String(), "ran [toolchain use 0.0.2]") {
		t.Fatalf("use printed %q", out)
	}
}

func TestInstallRefusesBadDownloads(t *testing.T) {
	const v = "0.0.1"
	good := goodEntries(t, v)
	with := func(e ...entry) []entry { return append(append([]entry{}, good...), e...) }
	cases := []struct {
		name    string
		entries []entry
		badSum  bool
		want    string
	}{
		{"wrong checksum", good, true, "does not match its checksum"},
		{"parent path", with(entry{"../evil.txt", nil}), false, "unsafe path"},
		{"backslash parent path", with(entry{`..\evil.txt`, nil}), false, "unsafe path"},
		{"absolute path", with(entry{"C:/evil.txt", nil}), false, "unsafe path"},
		{"alternate stream", with(entry{"bin/blood.exe:x", nil}), false, "unsafe path"},
		{"device name", with(entry{"bin/NUL", nil}), false, "unsafe path"},
		{"same path twice", with(entry{"BIN/Blood.exe", nil}), false, "duplicate path"},
		{"extra proof", with(entry{"share/blood/std-store/k2-std/ab12/proofs/p3", nil}), false, "does not match the archive's proof files"},
		{"no proof times", good[:5], false, "has no " + mtimesName},
		{"no library", good[:2], false, "does not hold"},
		{"other version", goodEntries(t, "0.0.7"), false, "expected Blood 0.0.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, _ := newApp(t, map[string][]byte{v: makeZip(t, c.entries)}, c.badSum)
			wantErr(t, a.run([]string{"install", v}), c.want)
			if a.store.installed(version{0, 0, 1}) {
				t.Error("installed anyway")
			}
			noLeftovers(t, a.store)
		})
	}
}

func TestDefaultLeavesForeignFoldersAlone(t *testing.T) {
	a, _ := newApp(t, map[string][]byte{"0.0.1": makeZip(t, goodEntries(t, "0.0.1"))}, false)
	keep := filepath.Join(a.store.link(), "keep.txt")
	must(t, os.MkdirAll(a.store.link(), 0o755))
	must(t, os.WriteFile(keep, nil, 0o644))
	wantErr(t, a.run([]string{"install", "0.0.1"}), "not a link made by bloodup")
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

func TestOffline(t *testing.T) {
	a, _ := newApp(t, nil, false)
	for _, on := range []string{"1", "TRUE", " yes "} {
		t.Setenv("BLOOD_OFFLINE", on)
		wantErr(t, a.run([]string{"install", "0.0.1"}), "BLOOD_OFFLINE")
	}
	t.Setenv("BLOOD_OFFLINE", "false")
	wantErr(t, a.run([]string{"install", "0.0.1"}), "404")
}

func TestParseVersion(t *testing.T) {
	for _, s := range []string{"", "1.2", "v1.2.3", "1.2.3-rc1", "01.2.3", `..\x`, "1.2.3\n", "1.2.9999999"} {
		if v, err := parseVersion(s); err == nil {
			t.Errorf("parseVersion(%q) accepted it as %v", s, v)
		}
	}
}

func TestAddToUserPath(t *testing.T) {
	name := fmt.Sprintf(`Software\bloodup-test-%d`, os.Getpid())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, name, registry.ALL_ACCESS)
	must(t, err)
	defer registry.DeleteKey(registry.CURRENT_USER, name)
	defer k.Close()

	must(t, k.SetExpandStringValue("Path", `%USERPROFILE%\bin;C:\x`))
	const dir = `C:\Blood\default\bin`
	for i, want := range []bool{true, false} {
		if changed, err := addToUserPath(name, dir); err != nil || changed != want {
			t.Fatalf("call %d: changed=%v err=%v", i, changed, err)
		}
	}
	got, kind, err := k.GetStringValue("Path")
	must(t, err)
	if got != dir+`;%USERPROFILE%\bin;C:\x` || kind != registry.EXPAND_SZ {
		t.Fatalf("PATH became %q (type %d)", got, kind)
	}
	must(t, k.SetExpandStringValue("Path", `C:\other;`+dir+`\;%USERPROFILE%\bin`))
	if changed, err := addToUserPath(name, dir); err != nil || !changed {
		t.Fatalf("moving to the front: changed=%v err=%v", changed, err)
	}
	if got, _, _ := k.GetStringValue("Path"); got != dir+`;C:\other;%USERPROFILE%\bin` {
		t.Fatalf("PATH became %q", got)
	}
	if !pathHas(got, os.Getenv("USERPROFILE")+`\BIN\`) {
		t.Error("pathHas does not expand variables or ignore case")
	}
}

func TestUninstallWhileInUse(t *testing.T) {
	a, _ := newApp(t, map[string][]byte{
		"0.0.1": makeZip(t, goodEntries(t, "0.0.1")),
		"0.0.2": makeZip(t, goodEntries(t, "0.0.2")),
	}, false)
	must(t, a.run([]string{"install", "0.0.2"}))
	must(t, a.run([]string{"install", "0.0.1"}))
	// An open file blocks renaming its folder, as a running blood.exe does.
	f, err := os.Open(a.store.exe(version{0, 0, 1}))
	must(t, err)
	defer f.Close()
	wantErr(t, a.run([]string{"uninstall", "0.0.1"}), "may be running")
	if !a.store.installed(version{0, 0, 1}) {
		t.Error("a refused uninstall still removed files")
	}
	noLeftovers(t, a.store)
}

func TestDefaultNeverDisappears(t *testing.T) {
	a, _ := newApp(t, map[string][]byte{
		"0.0.1": makeZip(t, goodEntries(t, "0.0.1")),
		"0.0.2": makeZip(t, goodEntries(t, "0.0.2")),
	}, false)
	must(t, a.run([]string{"install", "0.0.1"}))
	must(t, a.run([]string{"install", "0.0.2"}))
	a.out = io.Discard
	const writers, rounds = 4, 50
	done := make(chan error, writers)
	for i := range writers {
		go func() {
			var err error
			for range rounds {
				if e := a.run([]string{"default", fmt.Sprintf("0.0.%d", i%2+1)}); e != nil {
					err = e
				}
			}
			done <- err
		}()
	}
	for left := writers; left > 0; {
		select {
		case err := <-done:
			must(t, err)
			left--
		default:
			if _, err := os.Stat(filepath.Join(a.store.defaultBin(), "blood.exe")); err != nil {
				t.Errorf("the default vanished: %v", err)
			}
		}
	}
	noLeftovers(t, a.store)
}

func TestInstallCleansUpAfterAKill(t *testing.T) {
	a, _ := newApp(t, map[string][]byte{"0.0.1": makeZip(t, goodEntries(t, "0.0.1"))}, false)
	must(t, os.MkdirAll(filepath.Join(a.store.toolchains(), stagePrefix+"123", "tree"), 0o755))
	must(t, os.MkdirAll(a.store.root, 0o755))
	must(t, makeJunction(filepath.Join(a.store.root, ".default-next"), a.store.toolchains()))
	must(t, a.run([]string{"install", "0.0.1"}))
	noLeftovers(t, a.store)
}

func TestInstallRepairsAMissingDefault(t *testing.T) {
	a, _ := newApp(t, map[string][]byte{
		"0.0.1": makeZip(t, goodEntries(t, "0.0.1")),
		"0.0.2": makeZip(t, goodEntries(t, "0.0.2")),
	}, false)
	must(t, a.run([]string{"install", "0.0.1"}))
	must(t, removeTree(a.store.dir(version{0, 0, 1})))
	must(t, a.run([]string{"install", "0.0.2"}))
	if v, ok, err := a.store.defaultVersion(); err != nil || !ok || v.String() != "0.0.2" {
		t.Fatalf("default is %v %v %v", v, ok, err)
	}
}

func TestStalledAndCanceledDownloads(t *testing.T) {
	stall := make(chan struct{})
	started := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".txt") {
			fmt.Fprintf(w, "%x  blood-0.0.1-windows-x86_64.zip\n", sha256.Sum256(nil))
			return
		}
		w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-stall
	}))
	defer srv.Close()
	defer close(stall)
	a, _ := newApp(t, nil, false)
	a.releases.web = srv.URL
	a.releases.idle = 200 * time.Millisecond
	wantErr(t, a.run([]string{"install", "0.0.1"}), "no data arrived")
	<-started

	a.releases.idle = 10 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	a.ctx = ctx
	go func() { <-started; cancel() }()
	wantErr(t, a.run([]string{"install", "0.0.1"}), "canceled")
	noLeftovers(t, a.store)
}

func TestGlobCheckIgnoresCase(t *testing.T) {
	root := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "Lib", "10.0"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "Lib", "10.0", "kernel32.Lib"), nil, 0o644))
	if c := globCheck("SDK", "no", []string{root}, `Lib\*`, "kernel32.lib"); !c.ok {
		t.Error("did not find kernel32.Lib")
	}
}
