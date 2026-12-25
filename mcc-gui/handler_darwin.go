package main

/*
#cgo LDFLAGS: -framework AppKit
#include <stdlib.h>
#include "handler_darwin.h"
*/
import "C"

import (
	"errors"
	"path/filepath"
	"strings"
	"unsafe"
)

// cString takes over a string from C, "" for NULL.
func cString(s *C.char) string {
	defer C.free(unsafe.Pointer(s))
	return C.GoString(s)
}

// appBundle is the .app this program runs from, "" for a plain binary,
// which macOS can't open links with.
func appBundle() string {
	exe, err := appExe()
	if err != nil {
		return ""
	}
	if app, ok := strings.CutSuffix(filepath.Dir(exe), ".app/Contents/MacOS"); ok {
		return app + ".app"
	}
	return ""
}

func linksSupported() bool { return appBundle() != "" }

// routerLinkHandler is what macOS opens mcrouter:// links with. Every copy
// of the app offers to, by its Info.plist, so none is ours to remove.
func routerLinkHandler() linkHandler {
	app := cString(C.mccLinkApp())
	if app == "" {
		return linkHandler{}
	}
	path := C.CString(app)
	defer C.free(unsafe.Pointer(path))
	name := strings.TrimSuffix(filepath.Base(app), ".app")
	if cString(C.mccBundleID(path)) == appID {
		name = appName
	}
	return linkHandler{app: name, here: sameFile(app, appBundle())}
}

func registerLinkHandler() error {
	path := C.CString(appBundle())
	defer C.free(unsafe.Pointer(path))
	if failed := cString(C.mccTakeLinks(path)); failed != "" {
		return errors.New(failed)
	}
	return nil
}

func unregisterLinkHandler() error { return errors.ErrUnsupported }
