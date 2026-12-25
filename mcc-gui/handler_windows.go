package main

import (
	"cmp"
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// linkClass is where the current user's mcrouter:// handler is, the
// installer (package/mcc-gui.wxs) writes the same values.
const (
	classes   = `Software\Classes\`
	linkClass = classes + "mcrouter"
)

func regString(root registry.Key, key, name string) string {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	s, _, _ := k.GetStringValue(name)
	return s
}

// commandExe is the program a class's open command runs, "" without one.
func commandExe(root registry.Key, class string) string {
	args, err := windows.DecomposeCommandLine(regString(root, classes+class+`\shell\open\command`, ""))
	if err != nil || len(args) == 0 {
		return ""
	}
	return args[0]
}

func linksSupported() bool { return true }

// routerLinkHandler is what Windows opens mcrouter:// links with: the
// user's pick in Default apps, else the class of that name, the user's own
// before the computer's.
func routerLinkHandler() linkHandler {
	class := regString(registry.CURRENT_USER, `Software\Microsoft\Windows\Shell\Associations\UrlAssociations\mcrouter\UserChoice`, "ProgId")
	if class == "" {
		class = "mcrouter"
	}
	own := commandExe(registry.CURRENT_USER, class)
	run := cmp.Or(own, commandExe(registry.LOCAL_MACHINE, class))
	if run == "" {
		return linkHandler{}
	}
	name := strings.TrimSuffix(filepath.Base(run), filepath.Ext(run))
	if strings.HasPrefix(strings.ToLower(name), "mcc-gui") {
		name = appName
	}
	exe, err := appExe()
	return linkHandler{
		app:  name,
		here: err == nil && sameFile(run, exe),
		ours: strings.EqualFold(class, "mcrouter") && own != "",
	}
}

func registerLinkHandler() error {
	exe, err := appExe()
	if err != nil {
		return err
	}
	for _, v := range []struct{ key, name, value string }{
		{linkClass, "", "URL:MeshCentral Router"},
		{linkClass, "URL Protocol", ""},
		{linkClass + `\shell\open\command`, "", `"` + exe + `" "%1"`},
	} {
		k, _, err := registry.CreateKey(registry.CURRENT_USER, v.key, registry.SET_VALUE)
		if err != nil {
			return err
		}
		err = k.SetStringValue(v.name, v.value)
		k.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// unregisterLinkHandler takes the user's handler out, one registered for
// the whole computer then applies again. The class itself stays if another
// program keeps more in it, without a command it opens nothing.
func unregisterLinkHandler() error {
	if err := registry.DeleteKey(registry.CURRENT_USER, linkClass+`\shell\open\command`); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	for _, sub := range []string{`\shell\open`, `\shell`, ""} {
		if registry.DeleteKey(registry.CURRENT_USER, linkClass+sub) != nil {
			break
		}
	}
	return nil
}
