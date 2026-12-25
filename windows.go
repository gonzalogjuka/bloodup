package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// makeJunction links path to the folder target. Unlike symbolic links, junctions need no
// administrator rights or developer mode.
func makeJunction(path, target string) error {
	if err := os.Mkdir(path, 0o755); err != nil {
		return err
	}
	if err := pointJunction(path, target); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// pointJunction makes path, an empty folder or an existing junction, lead to target in one step.
func pointJunction(path, target string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	// REPARSE_DATA_BUFFER for a mount point: two NUL-terminated names after four offsets.
	sub, print := utf16.Encode([]rune(`\??\`+target)), utf16.Encode([]rune(target))
	names := append(append(append(sub, 0), print...), 0)
	le := binary.LittleEndian
	b := le.AppendUint32(nil, windows.IO_REPARSE_TAG_MOUNT_POINT)
	b = le.AppendUint16(b, uint16(8+2*len(names)))
	b = le.AppendUint16(b, 0)
	b = le.AppendUint16(b, 0)
	b = le.AppendUint16(b, uint16(2*len(sub)))
	b = le.AppendUint16(b, uint16(2*len(sub)+2))
	b = le.AppendUint16(b, uint16(2*len(print)))
	for _, u := range names {
		b = le.AppendUint16(b, u)
	}
	var n uint32
	if err := windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil); err != nil {
		return fmt.Errorf("linking %s: %w", path, err)
	}
	return nil
}

func samePath(a, b string) bool {
	clean := func(p string) string {
		p = strings.Trim(strings.TrimSpace(p), `"`)
		if x, err := registry.ExpandString(p); err == nil {
			p = x
		}
		return filepath.Clean(p)
	}
	return strings.EqualFold(clean(a), clean(b))
}

func pathHas(path, dir string) bool {
	for _, p := range strings.Split(path, ";") {
		if strings.TrimSpace(p) != "" && samePath(p, dir) {
			return true
		}
	}
	return false
}

// lock waits until no other bloodup is changing the same folder. Windows drops the lock if the
// process dies, so it can't go stale.
func (a app) lock() (unlock func(), err error) {
	if err := os.MkdirAll(a.store.root, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(a.store.root, "bloodup.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for waited := false; ; waited = true {
		err := windows.LockFileEx(windows.Handle(f.Fd()),
			windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			f.Close()
			return nil, fmt.Errorf("locking %s: %w", f.Name(), err)
		}
		if !waited {
			fmt.Fprintln(a.err, "waiting for another bloodup to finish...")
		}
		select {
		case <-a.ctx.Done():
			f.Close()
			return nil, a.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// addToUserPath puts dir first in the PATH stored under key, keeping %VARIABLES% as they are.
func addToUserPath(key, dir string) (changed bool, err error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer k.Close()
	old, kind, err := k.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return false, err // unreadable: never overwrite it
	}
	entries := []string{dir}
	for _, p := range strings.Split(old, ";") {
		if strings.TrimSpace(p) != "" && !samePath(p, dir) {
			entries = append(entries, p)
		}
	}
	if first, _, _ := strings.Cut(old, ";"); strings.TrimSpace(first) != "" && samePath(first, dir) {
		return false, nil
	}
	val := strings.Join(entries, ";")
	if kind == registry.SZ {
		return true, k.SetStringValue("Path", val)
	}
	return true, k.SetExpandStringValue("Path", val)
}

// announceEnvironment tells Explorer to reload variables, so new terminals see the change.
func announceEnvironment() {
	name, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	const hwndBroadcast, wmSettingChange, smtoAbortIfHung = 0xffff, 0x1a, 0x2
	windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(name)), smtoAbortIfHung, 2000, 0)
}

func (a app) setup() error {
	changed, err := addToUserPath("Environment", a.store.defaultBin())
	if err != nil {
		return fmt.Errorf("updating your PATH: %w", err)
	}
	if !changed {
		fmt.Fprintln(a.out, "Blood is already first in your PATH")
		return nil
	}
	announceEnvironment()
	fmt.Fprintf(a.out, "added %s to your PATH; open a new terminal to use blood\n", a.store.defaultBin())
	return nil
}

// retryLocked repeats a rename or removal for a few seconds while Windows reports the files as in
// use. Antivirus programs briefly hold executables that were just written or run.
func retryLocked(op func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, 500*time.Millisecond) {
		err := op()
		locked := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
			errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
		if !locked || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}

func removeTree(dir string) error {
	return retryLocked(func() error { return os.RemoveAll(dir) })
}

func rename(from, to string) error {
	return retryLocked(func() error { return os.Rename(from, to) })
}
