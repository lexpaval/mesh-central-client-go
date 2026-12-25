package main

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func init() { userPathHas, setUserPath = inUserPath, changeUserPath }

// userPath is the user's own PATH as the registry has it, its variables not
// expanded, with the value's type.
func userPath() (string, uint32, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
	if err != nil {
		return "", 0, err
	}
	defer k.Close()
	s, typ, err := k.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	return s, typ, err
}

// isDir says whether PATH entry e is dir.
func isDir(e, dir string) bool {
	if x, err := registry.ExpandString(e); err == nil {
		e = x
	}
	return e != "" && strings.EqualFold(filepath.Clean(strings.Trim(e, `"`)), filepath.Clean(dir))
}

func inUserPath(dir string) bool {
	s, _, _ := userPath()
	return slices.ContainsFunc(strings.Split(s, ";"), func(e string) bool { return isDir(e, dir) })
}

// changeUserPath puts dir at the end of the user's PATH or takes it out,
// leaving the rest as it is, and tells Explorer, so new terminals get it.
func changeUserPath(dir string, on bool) error {
	if inUserPath(dir) == on {
		return nil
	}
	s, typ, err := userPath()
	if err != nil {
		return err
	}
	if on {
		if s != "" && !strings.HasSuffix(s, ";") {
			s += ";"
		}
		s += dir
	} else {
		s = strings.Join(slices.DeleteFunc(strings.Split(s, ";"), func(e string) bool { return isDir(e, dir) }), ";")
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if typ == registry.SZ {
		err = k.SetStringValue("Path", s)
	} else {
		err = k.SetExpandStringValue("Path", s)
	}
	if err != nil {
		return err
	}
	const (
		hwndBroadcast   = 0xffff
		wmSettingChange = 0x1a
		abortIfHung     = 2
	)
	what, _ := windows.UTF16PtrFromString("Environment")
	windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(what)), abortIfHung, 1000, 0)
	return nil
}
