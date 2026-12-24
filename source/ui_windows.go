package main

// Connects the main window (editor.html) to the app.

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	pShowAsync    = user32.NewProc("ShowWindowAsync")
	pIsIconic     = user32.NewProc("IsIconic")
	pMetrics      = user32.NewProc("GetSystemMetrics")
	pTranslate    = user32.NewProc("TranslateMessage")
	pFindWindow   = user32.NewProc("FindWindowW")
	pForeground   = user32.NewProc("GetForegroundWindow")
	pAllowSetFg   = user32.NewProc("AllowSetForegroundWindow")
	pBrowse       = shell32.NewProc("SHBrowseForFolderW")
	pPathFromList = shell32.NewProc("SHGetPathFromIDListW")
)

// pageInfo is what the window shows besides the settings.
type pageInfo struct {
	Saved       string `json:"saved"`
	SaveError   string `json:"saveError"`
	SaveCount   int    `json:"saveCount"`
	Updating    string `json:"updating"`
	UpdateError string `json:"updateError"`
	Updated     bool   `json:"updated"`
	NewVersion  string `json:"newVersion"` // one that can be downloaded
}

type pageStore struct {
	mu sync.Mutex
	v  pageInfo
}

var page pageStore

func (p *pageStore) set(f func(*pageInfo)) { p.mu.Lock(); f(&p.v); p.mu.Unlock() }
func (p *pageStore) get() pageInfo         { p.mu.Lock(); defer p.mu.Unlock(); return p.v }

func (a *App) pageState() any {
	recordWindow()
	tray := inTray()
	n, _, _ := pMetrics.Call(80)
	cfg, rate := a.live.Load().(liveSettings).cfg, -1.0
	if a.on.Load() {
		rate = recording.perSecond(now(), cfg.FPS)
	}
	return struct {
		pageInfo
		On        bool    `json:"on"`
		Status    string  `json:"status"`
		HotkeyOK  bool    `json:"hotkeyOK"`
		CanUpdate bool    `json:"canUpdate"`
		Startup   bool    `json:"startup"`
		Displays  int     `json:"displays"`
		InTray    int     `json:"inTray"` // seconds
		Split     string  `json:"splitProblem"`
		Usage     Usage   `json:"usage"`
		Rate      float64 `json:"rate"`
		Config    Config  `json:"config"`
	}{page.get(), a.on.Load(), a.text.Load().(string), a.hotkeyOK.Load(), canUpdate(), startupOn(),
		int(n), tray, splitText(), currentUsage(tray == 0 && !minimised()), rate, cfg}
}

// ---------- running page requests on the window thread ----------

var calls = make(chan func(), 16)

func (a *App) onWindowThread(f func() error) error {
	done := make(chan error, 1)
	calls <- func() { done <- f() }
	pPostMessage.Call(a.hwnd, wmCall, 0, 0)
	return <-done
}

func runCalls() {
	select {
	case f := <-calls:
		f()
	default:
	}
}

func splitText() string { s, _ := splitProblem.Load().(string); return s }

func encoderChosen(p pipeline) { lastPipeline.Store(p) }

func (a *App) pageAction(action string, body []byte) (any, error) {
	switch action {
	case "toggle":
		return true, a.onWindowThread(func() error {
			if a.on.Load() {
				a.stopEngine()
			} else {
				a.startEngine()
			}
			return nil
		})
	case "save":
		return true, a.onWindowThread(func() error { a.saveClip(); return nil })
	case "folder":
		return true, a.onWindowThread(func() error { a.openClips(); return nil })
	case "browse":
		var dir string
		err := a.onWindowThread(func() error { dir = browseFolder(); return nil })
		return dir, err
	case "mics":
		return listMics()
	case "settings":
		return true, a.onWindowThread(func() error { return a.applySettings(body) })
	case "update":
		return true, a.onWindowThread(func() error {
			if canUpdate() || page.get().NewVersion != "" {
				a.startUpdate()
			}
			return nil
		})
	case "dismiss":
		page.set(func(p *pageInfo) { p.UpdateError = "" })
		return true, nil
	case "closed":
		pageClosed(string(body))
		return true, nil
	case "park":
		if inTray() > 0 {
			parked.Store(true)
			closeWindow()
		}
		return true, nil
	case "quit":
		pPostMessage.Call(a.hwnd, 0x0010, 0, 0)
		return true, nil
	}
	return nil, errors.New("unknown action")
}

func (a *App) applySettings(body []byte) error {
	in := struct {
		*Config
		Startup bool `json:"startup"`
	}{Config: &Config{}, Startup: startupOn()}
	*in.Config = a.cfg
	if err := json.Unmarshal(body, &in); err != nil {
		return err
	}
	c := *in.Config
	c.FFmpegPath, c.AudioOffsetMs = a.cfg.FFmpegPath, a.cfg.AudioOffsetMs
	c.limit()
	mod, vk, ok := parseHotkey(c.Hotkey)
	if !ok {
		return errors.New("That hotkey can't be used. Try a letter, number, F-key, Insert, Home, End, Page Up, Page Down or Pause.")
	}
	if mod&(1|2|8) == 0 && vk >= '0' && vk <= 'Z' {
		return errors.New("Add Ctrl or Alt to the hotkey. Otherwise you couldn't type that key in other apps.")
	}
	for _, f := range []struct{ name, dir string }{{"recordings", c.OutputFolder}, {"output", c.TrimFolder}} {
		if !filepath.IsAbs(f.dir) {
			return errors.New("The " + f.name + " folder needs a full path, like D:\\Clips.")
		}
		if err := os.MkdirAll(f.dir, 0o755); err != nil {
			return errors.New("That " + f.name + " folder can't be used: " + err.Error())
		}
	}
	if in.Startup != startupOn() {
		setStartup(in.Startup)
	}
	if c != a.cfg {
		hk := c.Hotkey != a.cfg.Hotkey
		if c.SplitAudio != a.cfg.SplitAudio {
			os.Remove(splitMarker())
		}
		same := c
		same.MinimizeToTray, same.TrimFolder = a.cfg.MinimizeToTray, a.cfg.TrimFolder
		if same == a.cfg { // nothing about recording changed: keep the buffer
			a.cfg = c
			err := saveConfig(a.cfgPath, c)
			a.stampConfig()
			a.publish()
			return err
		}
		a.change(func(p *Config) { *p = c })
		if hk {
			a.registerHotkey()
		}
	}
	return nil
}

// Global, so the buffers stay put while the dialog runs our window code.
var browseBuf [2][260]uint16

func browseFolder() string {
	type info struct {
		owner, root, name, title uintptr
		flags                    uint32
		fn, param                uintptr
		image                    int32
	}
	name, path := &browseBuf[0], &browseBuf[1]
	*name, *path = [260]uint16{}, [260]uint16{}
	owner, _, _ := pForeground.Call() // our page was just clicked: open on top of it
	b := info{owner: owner, name: uintptr(unsafe.Pointer(name)), title: w("Choose a folder"), flags: 0x41}
	id, _, _ := pBrowse.Call(uintptr(unsafe.Pointer(&b)))
	if id == 0 {
		return ""
	}
	defer coTaskMemFree.Call(id)
	if ok, _, _ := pPathFromList.Call(id, uintptr(unsafe.Pointer(path))); ok == 0 {
		return ""
	}
	return syscall.UTF16ToString(path[:])
}

var opened time.Time // when a window was last asked for; window thread only

// showWindow brings the open window forward, or opens it. A double-click, or
// any more clicks while the browser is starting, still opens just one.
func (a *App) showWindow() {
	leftTray()
	if h := findWindow(); h != 0 {
		min, _, _ := pIsIconic.Call(h)
		if v, _, _ := pIsVisible.Call(h); min != 0 || v == 0 {
			pShowAsync.Call(h, 9)
		}
		pSetForeground.Call(h)
		return
	}
	if time.Since(opened) < 10*time.Second && !editor.seenSince(opened) {
		return // it's on its way
	}
	opened = time.Now()
	url, err := editor.url()
	if err != nil {
		log.Printf("window: %v", err)
		msgBox("The window couldn't be opened.\n\n"+err.Error(), 0x30)
		return
	}
	// Edge comes with Windows, and app mode gives the page its own window.
	for _, p := range []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(os.Getenv("ProgramFiles"), `Google\Chrome\Application\chrome.exe`),
	} {
		if _, err := os.Stat(p); err == nil {
			placeWindow()
			open(p, "--app="+url+" --window-size=1320,860")
			return
		}
	}
	open(url, "")
}
