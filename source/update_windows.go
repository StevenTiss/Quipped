package main

// Updating: get the new version in the background, swap it in, and restart.
// The current one keeps running until then. With a source folder next to the
// app, that's what gets built; otherwise it's downloaded from GitHub.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var updating struct {
	busy bool // window thread only
	err  error
}

func sourceDir() string { return filepath.Join(filepath.Dir(appPath()), "source") }

func canUpdate() bool {
	_, err := os.Stat(filepath.Join(sourceDir(), "main_windows.go"))
	return err == nil
}

func findGo() string {
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, `go-portable\go\bin\go.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Go\bin\go.exe`),
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	p, _ := exec.LookPath("go.exe")
	return p
}

// startUpdate runs on the window thread; finishUpdate is called there later.
func (a *App) startUpdate() {
	if updating.busy {
		return
	}
	updating.busy = true
	how, doing := buildUpdate, "Building the update…"
	if !canUpdate() {
		how, doing = downloadUpdate, "Downloading the update…"
	}
	page.set(func(p *pageInfo) { p.Updating, p.UpdateError, p.Updated = doing, "", false })
	log.Print("update: ", doing)
	go func() {
		updating.err = how()
		if updating.err == nil {
			for a.saving.Load() || editor.busy() { // let clips finish saving
				time.Sleep(200 * time.Millisecond)
			}
		}
		pPostMessage.Call(a.hwnd, wmUpdate, 0, 0)
	}()
}

func buildUpdate() error {
	goExe := findGo()
	if goExe == "" {
		return errors.New("Go wasn't found. It should be in the go-portable folder in your user folder.")
	}
	next := siblingPath("new")
	os.Remove(next)
	cmd := exec.Command(goExe, "build", "-trimpath", "-ldflags", "-H windowsgui -s -w", "-o", next, ".")
	cmd.Dir = sourceDir()
	hide(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out) + "\n" + err.Error()))
	}
	if _, err := os.Stat(next); err != nil {
		return errors.New("the build finished but produced no app")
	}
	return nil
}

// watchReleases looks for a newer version soon after starting, then every six
// hours. Copies that build themselves don't need it.
func watchReleases() {
	time.Sleep(8 * time.Second)
	mine, err := fileSum(appPath())
	if err != nil {
		log.Printf("update check: %v", err)
		return
	}
	last := ""
	for ; ; time.Sleep(6 * time.Hour) {
		if canUpdate() {
			continue
		}
		r, err := latestRelease(context.Background())
		for i := 0; i < 5 && err != nil && !errors.Is(err, errNoRelease); i++ { // perhaps not online yet
			time.Sleep(time.Minute)
			r, err = latestRelease(context.Background())
		}
		if err != nil && !errors.Is(err, errNoRelease) {
			if err.Error() != last {
				last = err.Error()
				log.Printf("update check: %v", err)
			}
			continue
		}
		tag := ""
		if err == nil && r.sum != mine { // it's identified by its contents, not its number
			tag = r.tag
			log.Printf("update check: %s is available", tag)
		}
		page.set(func(p *pageInfo) { p.NewVersion = tag })
	}
}

func downloadUpdate() error {
	r, err := latestRelease(context.Background())
	if err != nil {
		return fmt.Errorf("couldn't get the update: %w", err)
	}
	next := siblingPath("new")
	os.Remove(next)
	err = r.download(context.Background(), next, func(percent int) {
		page.set(func(p *pageInfo) { p.Updating = fmt.Sprintf("Downloading the update… %d%%", percent) })
	})
	if err != nil {
		return err
	}
	if s, err := fileSum(next); err != nil { // Windows may have objected to it
		return err
	} else if s != r.sum {
		return errors.New("the download was changed after it was saved, so it wasn't used")
	}
	return nil
}

// blocked reports whether Windows Security stopped the new version.
func blocked(err error) bool {
	return errors.Is(err, syscall.Errno(225)) || errors.Is(err, syscall.Errno(226))
}

// siblingPath is e.g. Quipped.new.exe, beside the running app.
func siblingPath(tag string) string {
	p := appPath()
	ext := filepath.Ext(p)
	return strings.TrimSuffix(p, ext) + "." + tag + ext
}

func (a *App) finishUpdate() {
	err := updating.err
	if err == nil {
		page.set(func(p *pageInfo) { p.Updating = "Restarting…" })
		err = swapAndRestart()
	}
	if err != nil {
		updating.busy = false
		log.Printf("update failed: %v", err)
		msg := err.Error()
		if blocked(err) {
			msg = "Windows Security blocked the new version. Keep using this one, and tell whoever gave you Quipped.\n\n" + msg
		}
		if r := []rune(msg); len(r) > 1200 {
			msg = string(r[:1200]) + "…"
		}
		page.set(func(p *pageInfo) { p.Updating, p.UpdateError = "", msg })
		return
	}
	pPostMessage.Call(a.hwnd, 0x0010, 0, 0) // quit; the new copy is waiting
}

// Windows won't overwrite a running app, but it will rename one.
func swapAndRestart() error {
	exe, old, next := appPath(), siblingPath("old"), siblingPath("new")
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(next, exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	pAllowSetFg.Call(0xFFFFFFFF)
	if err := exec.Command(exe, "--updated", editor.handover()).Start(); err != nil {
		os.Rename(exe, next)
		os.Rename(old, exe)
		return err
	}
	return nil
}

func removeOldVersion(old string) {
	for i := 0; i < 20; i++ {
		if err := os.Remove(old); err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
