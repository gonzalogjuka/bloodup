// Command bloodup installs and switches Blood compiler versions on Windows.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
)

const usage = `bloodup installs and switches Blood versions on Windows.

usage: bloodup <command>

  install [X.Y.Z|latest]   download, verify and install a version (default: latest)
  update                   install the latest version and make it the default
  list [--remote]          show installed versions, or the ones you can install
  default X.Y.Z            choose the version that runs outside pinned projects
  use X.Y.Z                pin a version in the current project
  run X.Y.Z [ARGS...]      run one version directly
  uninstall X.Y.Z          remove a version
  setup                    add Blood to your user PATH
  doctor                   check that Blood can run and build here

Versions live in %LOCALAPPDATA%\Blood\toolchains, where blood looks for them.
Set BLOODUP_HOME to keep them in another folder.
`

type app struct {
	ctx      context.Context // canceled by Ctrl+C
	store    store
	releases releases
	out, err io.Writer
}

// buildVersion is set by the release build.
var buildVersion = "dev"

// exitCode carries a child's exit status through the error path without printing anything.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func main() {
	st, err := defaultStore()
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		a := app{ctx: ctx, store: st, releases: defaultReleases(), out: os.Stdout, err: os.Stderr}
		err = a.run(os.Args[1:])
		stop()
	}
	var code exitCode
	if errors.As(err, &code) {
		os.Exit(int(code))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bloodup:", err)
		os.Exit(1)
	}
}

func (a app) run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(a.out, usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version":
		fmt.Fprintln(a.out, "bloodup", buildVersion)
		return nil
	case "install", "update", "default", "uninstall":
		// One at a time: these change which versions exist and which one is the default.
		unlock, err := a.lock()
		if err != nil {
			return err
		}
		defer unlock()
	}
	switch cmd {
	case "run":
		if len(rest) == 0 {
			return errors.New("run needs a version, for example: bloodup run 0.0.23 check")
		}
		return a.runVersion(rest[0], rest[1:])
	case "install":
		if len(rest) > 1 {
			return errors.New("install takes one version")
		}
		want := "latest"
		if len(rest) == 1 {
			want = rest[0]
		}
		_, err := a.install(want)
		return err
	case "list":
		if len(rest) == 1 && rest[0] == "--remote" {
			return a.listRemote()
		}
		if len(rest) != 0 {
			return errors.New("list takes only --remote")
		}
		return a.list()
	case "update", "setup", "doctor":
		if len(rest) != 0 {
			return fmt.Errorf("%s takes no arguments", cmd)
		}
		switch cmd {
		case "update":
			return a.update()
		case "setup":
			return a.setup()
		}
		return a.doctor()
	case "default", "use", "uninstall":
		if len(rest) != 1 {
			return fmt.Errorf("%s needs one version, for example: bloodup %s 0.0.23", cmd, cmd)
		}
		v, err := parseVersion(rest[0])
		if err != nil {
			return err
		}
		switch cmd {
		case "default":
			return a.setDefault(v)
		case "use":
			return a.use(v)
		}
		return a.uninstall(v)
	}
	return fmt.Errorf("unknown command %q; run bloodup help", cmd)
}

// install returns the installed version. The first one installed becomes the default.
func (a app) install(want string) (version, error) {
	var v version
	var err error
	if want == "latest" {
		v, err = a.releases.latest(a.ctx)
	} else {
		v, err = parseVersion(want)
	}
	if err != nil {
		return v, err
	}
	if a.store.installed(v) {
		fmt.Fprintf(a.out, "Blood %s is already installed\n", v)
	} else {
		fmt.Fprintf(a.err, "downloading Blood %s...\n", v)
		if err := a.store.install(a.ctx, a.releases, v); err != nil {
			return v, err
		}
		fmt.Fprintf(a.out, "installed Blood %s\n", v)
	}
	def, ok, err := a.store.defaultVersion()
	if err != nil || (ok && a.store.installed(def)) {
		return v, err
	}
	return v, a.setDefault(v)
}

func (a app) update() error {
	v, err := a.install("latest")
	if err != nil {
		return err
	}
	if cur, ok, err := a.store.defaultVersion(); err != nil || (ok && cur == v) {
		return err
	}
	return a.setDefault(v)
}

func (a app) list() error {
	vs, err := a.store.list()
	if err != nil {
		return err
	}
	if len(vs) == 0 {
		fmt.Fprintln(a.out, "no versions installed; run: bloodup install")
		return nil
	}
	def, ok, err := a.store.defaultVersion()
	if err != nil {
		return err
	}
	for _, v := range vs {
		mark := ""
		if ok && v == def {
			mark = " (default)"
		}
		fmt.Fprintf(a.out, "%s%s\n", v, mark)
	}
	return nil
}

func (a app) listRemote() error {
	vs, err := a.releases.available(a.ctx)
	if err != nil {
		return err
	}
	for _, v := range vs {
		mark := ""
		if a.store.installed(v) {
			mark = " (installed)"
		}
		fmt.Fprintf(a.out, "%s%s\n", v, mark)
	}
	return nil
}

func (a app) setDefault(v version) error {
	if err := a.needInstalled(v); err != nil {
		return err
	}
	if err := a.store.setDefault(v); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "default is now Blood %s\n", v)
	if !pathHas(os.Getenv("PATH"), a.store.defaultBin()) {
		fmt.Fprintln(a.out, "run bloodup setup once, then open a new terminal, to use the blood command")
	}
	return nil
}

func (a app) needInstalled(v version) error {
	if !a.store.installed(v) {
		return fmt.Errorf("Blood %s is not installed; run: bloodup install %s", v, v)
	}
	return nil
}

func (a app) uninstall(v version) error {
	if err := a.needInstalled(v); err != nil {
		return err
	}
	if def, ok, err := a.store.defaultVersion(); err != nil {
		return err
	} else if ok && def == v {
		return fmt.Errorf("Blood %s is the default; choose another with bloodup default first", v)
	}
	if err := a.store.uninstall(v); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "removed Blood %s\n", v)
	return nil
}

func (a app) runVersion(raw string, args []string) error {
	v, err := parseVersion(raw)
	if err != nil {
		return err
	}
	if err := a.needInstalled(v); err != nil {
		return err
	}
	cmd := a.bloodCmd(v, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
	return childError(cmd.Run())
}

func childError(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return exitCode(ee.ExitCode())
	}
	return err
}

// bloodCmd runs exactly version v: BLOOD_TOOLCHAIN overrides any project pin.
func (a app) bloodCmd(v version, args ...string) *exec.Cmd {
	cmd := exec.Command(a.store.exe(v), args...)
	cmd.Env = append(cleanEnv(os.Environ()), "BLOOD_TOOLCHAIN="+v.String())
	return cmd
}

// cleanEnv drops variables that would make a child use another version or its library.
func cleanEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		name, val, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "BLOOD_TOOLCHAIN", "BLOOD_TOOLCHAIN_ACTIVE":
			continue
		case "BLOOD_STD_STORE":
			// Blood treats these values as "no library"; anything else is another version's path.
			if t := strings.TrimSpace(val); t != "" && t != "0" && t != "off" && t != "none" {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// use pins v, unless the default blood would then refuse to open the project.
func (a app) use(v version) error {
	if err := a.needInstalled(v); err != nil {
		return err
	}
	if def, ok, err := a.store.defaultVersion(); err != nil {
		return err
	} else if ok && def != v && a.store.installed(def) {
		if err := a.probePin(def, v); err != nil {
			return err
		}
	}
	cmd := a.bloodCmd(v, "toolchain", "use", v.String())
	cmd.Stdout, cmd.Stderr = a.out, a.err
	return childError(cmd.Run())
}

// probePin asks version def to open a throwaway project pinned to v. Blood refuses pins below a
// minimum that each release sets, so asking it is the only check that stays right.
func (a app) probePin(def, v version) error {
	dir, err := os.MkdirTemp("", "bloodup-probe-")
	if err != nil {
		return err
	}
	defer removeTree(dir)
	manifest := fmt.Sprintf("Package {\n    name: \"probe\"\n    toolchain: %q\n}\n", v)
	if err := os.WriteFile(dir+`\package.blood`, []byte(manifest), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(a.store.exe(def), "guide", "list")
	cmd.Dir = dir
	cmd.Env = append(cleanEnv(os.Environ()), "BLOOD_TOOLCHAIN_AUTO=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		reason := strings.TrimSpace(string(out))
		if reason == "" {
			reason = err.Error()
		}
		return fmt.Errorf("not pinned: your default, Blood %s, would refuse this project.\n  %s\nRun this version directly instead: bloodup run %s check", def, reason, v)
	}
	return nil
}
