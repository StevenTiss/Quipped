package main

// The app was first called ClipBack. This moves an existing copy over to the
// new name the first time it runs: its settings, startup entry and file name.

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// oldName also stays in the hidden names that keep two copies from running at
// once, so an old copy and a new one can't both be recording.
const oldName = "ClipBack"

// exePath is where the app is now. Windows keeps reporting the path it was
// started from, even after the file is renamed.
var exePath, _ = os.Executable()

func appPath() string { return exePath }

// settingsDir returns the settings folder, bringing the old one along.
func settingsDir(base string) string {
	dir, old := filepath.Join(base, appName), filepath.Join(base, oldName)
	if _, err := os.Stat(filepath.Join(old, "settings.json")); err != nil {
		return dir
	}
	if _, err := os.Stat(dir); err == nil {
		return dir
	}
	for i := 0; i < 20; i++ { // the old version may still be closing its files
		if os.Rename(old, dir) == nil {
			return dir
		}
		time.Sleep(100 * time.Millisecond)
	}
	return old // still works; the next start tries again
}

func takeNewName() {
	if strings.EqualFold(filepath.Base(exePath), oldName+".exe") {
		next := filepath.Join(filepath.Dir(exePath), appName+".exe")
		if _, err := os.Stat(next); os.IsNotExist(err) {
			if err := os.Rename(exePath, next); err != nil {
				log.Printf("rename: %v", err)
			} else {
				exePath = next
				log.Print("renamed to " + appName + ".exe")
			}
		}
	}
	if r, _, _ := pRegGet.Call(hkcu, w(runKey), w(oldName), 2, 0, 0, 0); r == 0 {
		setStartup(true)
		if startupOn() {
			pRegDel.Call(hkcu, w(runKey), w(oldName))
		}
	}
}
