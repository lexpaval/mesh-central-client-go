package main

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func init() {
	startConsole = startInConsole
	schemeApp = func(scheme string) (has, known bool) { return registered(scheme), true }
}

// registered says whether scheme:// links have an application: one
// registered the classic way, or the user's pick among those that aren't.
func registered(scheme string) bool {
	for _, v := range []struct {
		root      registry.Key
		key, name string
	}{
		{registry.CLASSES_ROOT, scheme, "URL Protocol"},
		{registry.CURRENT_USER, `Software\Microsoft\Windows\Shell\Associations\UrlAssociations\` + scheme + `\UserChoice`, "ProgId"},
	} {
		k, err := registry.OpenKey(v.root, v.key, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		_, _, err = k.GetStringValue(v.name)
		k.Close()
		if err == nil {
			return true
		}
	}
	return false
}

// startInConsole starts an external client and leaves it running, a console
// program such as ssh.exe in a console of its own. exec.Cmd can't do that:
// it always hands the child standard handles, NUL from a GUI process, so
// ssh showed its password prompt, which it reads and writes through
// CONIN$/CONOUT$, and then sent the session to NUL. Without
// STARTF_USESTDHANDLES the child uses its new console's handles. GUI
// programs ignore CREATE_NEW_CONSOLE.
func startInConsole(cmd *exec.Cmd) error {
	if cmd.Err != nil { // lookup of the program failed
		return cmd.Err
	}
	app, err := windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return err
	}
	si := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	var pi windows.ProcessInformation
	if err := windows.CreateProcess(app, line, nil, nil, false, windows.CREATE_NEW_CONSOLE|windows.CREATE_UNICODE_ENVIRONMENT, nil, nil, &si, &pi); err != nil {
		return &exec.Error{Name: cmd.Path, Err: err}
	}
	windows.CloseHandle(pi.Thread)
	windows.CloseHandle(pi.Process)
	return nil
}
