package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const downloadFilter = ",hwdownload,format=bgra,format=nv12"

func captureSource(c Config) string {
	cur := 0
	if c.ShowCursor {
		cur = 1
	}
	return fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d", c.Monitor, c.FPS, cur)
}

// systemDLL loads one of Windows' own libraries from Windows' own folder, so a
// file of the same name left beside the app can't be loaded in its place.
func systemDLL(name string) *syscall.LazyDLL {
	var b [300]uint16
	n, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW").Call(uintptr(unsafe.Pointer(&b)), uintptr(len(b)))
	if n == 0 || n >= uintptr(len(b)) {
		return syscall.NewLazyDLL(name + ".dll")
	}
	return syscall.NewLazyDLL(syscall.UTF16ToString(b[:n]) + `\` + name + ".dll")
}

func hide(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

var (
	pCreateJob    = kernel32.NewProc("CreateJobObjectW")
	pSetJob       = kernel32.NewProc("SetInformationJobObject")
	pAssignJob    = kernel32.NewProc("AssignProcessToJobObject")
	pTerminateJob = kernel32.NewProc("TerminateJobObject")
)

// ownTree ties FFmpeg, and anything it launches (Scoop and Chocolatey install
// a launcher), to this app: all of it ends on stop, or if this app crashes.
func ownTree(cmd *exec.Cmd) func() { return newTree(cmd).end }

func newTree(cmd *exec.Cmd) *procJob {
	job, _, _ := pCreateJob.Call(0, 0)
	if job == 0 {
		return &procJob{}
	}
	var info [18]uint64                           // JOBOBJECT_EXTENDED_LIMIT_INFORMATION, 144 bytes
	*(*uint32)(unsafe.Pointer(&info[2])) = 0x2000 // KILL_ON_JOB_CLOSE
	pSetJob.Call(job, 9, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if h, err := syscall.OpenProcess(0x0101, false, uint32(cmd.Process.Pid)); err == nil {
		pAssignJob.Call(job, uintptr(h))
		syscall.CloseHandle(h)
	}
	return trackJob(job)
}

var (
	kernel32 = systemDLL("kernel32")
	user32   = systemDLL("user32")
	shell32  = systemDLL("shell32")
	advapi32 = systemDLL("advapi32")

	pQPC         = kernel32.NewProc("QueryPerformanceCounter")
	pQPF         = kernel32.NewProc("QueryPerformanceFrequency")
	pCreateMutex = kernel32.NewProc("CreateMutexW")
	pModule      = kernel32.NewProc("GetModuleHandleW")

	pRegisterClass   = user32.NewProc("RegisterClassExW")
	pCreateWindow    = user32.NewProc("CreateWindowExW")
	pDefWindowProc   = user32.NewProc("DefWindowProcW")
	pGetMessage      = user32.NewProc("GetMessageW")
	pDispatch        = user32.NewProc("DispatchMessageW")
	pPostMessage     = user32.NewProc("PostMessageW")
	pPostQuit        = user32.NewProc("PostQuitMessage")
	pRegMessage      = user32.NewProc("RegisterWindowMessageW")
	pRegisterHotKey  = user32.NewProc("RegisterHotKey")
	pUnregisterHot   = user32.NewProc("UnregisterHotKey")
	pCreatePopupMenu = user32.NewProc("CreatePopupMenu")
	pAppendMenu      = user32.NewProc("AppendMenuW")
	pTrackMenu       = user32.NewProc("TrackPopupMenu")
	pDestroyMenu     = user32.NewProc("DestroyMenu")
	pSetForeground   = user32.NewProc("SetForegroundWindow")
	pCursorPos       = user32.NewProc("GetCursorPos")
	pCreateIcon      = user32.NewProc("CreateIcon")
	pMessageBox      = user32.NewProc("MessageBoxW")
	pBeep            = user32.NewProc("MessageBeep")

	pNotifyIcon   = shell32.NewProc("Shell_NotifyIconW")
	pShellExecute = shell32.NewProc("ShellExecuteW")

	pRegSet = advapi32.NewProc("RegSetKeyValueW")
	pRegDel = advapi32.NewProc("RegDeleteKeyValueW")
	pRegGet = advapi32.NewProc("RegGetValueW")
)

var qpf = func() float64 {
	var f int64
	pQPF.Call(uintptr(unsafe.Pointer(&f)))
	return float64(f)
}()

func now() float64 {
	var c int64
	pQPC.Call(uintptr(unsafe.Pointer(&c)))
	return float64(c) / qpf
}

// w converts a string for Windows. Recent strings are held in a small ring so
// the garbage collector can't free one while Windows is still reading it.
var held struct {
	sync.Mutex
	p [512]*uint16
	i int
}

func w(s string) uintptr {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("?")
	}
	held.Lock()
	held.p[held.i%len(held.p)] = p
	held.i++
	held.Unlock()
	return uintptr(unsafe.Pointer(p))
}

// ---------- app state ----------

const (
	appName  = "Quipped"
	wmTray   = 0x8001
	wmReload = 0x8002
	wmQuit   = 0x8003
	wmIcon   = 0x8004
	wmShow   = 0x8005
	wmUpdate = 0x8006
	wmCall   = 0x8007

	idSave = iota + 100
	idToggle
	idSys
	idMic
	idFolder
	idSettings
	idLog
	idQuit
	idLength = 200
)

var lengths = []int{15, 30, 60, 120, 300, 600}

type App struct {
	mu       sync.Mutex // guards engine and cfg swaps
	cfg      Config
	cfgPath  string
	logPath  string
	ffmpeg   string
	engine   *Engine
	hwnd     uintptr
	icons    [2]uintptr
	text     atomic.Value
	on       atomic.Bool
	hotkeyOK atomic.Bool
	taskbar  uint32
	cfgTime  time.Time
	saving   atomic.Bool

	live      atomic.Value // liveSettings
	clickFile atomic.Value // clip shown by the latest pop-up, or ""
}

var app App

func msgBox(text string, flags uintptr) uintptr {
	r, _, _ := pMessageBox.Call(0, w(text), w(appName), flags|0x10000)
	return r
}

// singleInstance reports whether this is the only copy running. After an
// update it waits for the previous version to finish and exit.
func singleInstance(wait bool) bool {
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		h, _, err := pCreateMutex.Call(0, 0, w(oldName+"SingleInstance"))
		if err != syscall.Errno(183) {
			return true
		}
		syscall.CloseHandle(syscall.Handle(h))
		if !wait || time.Now().After(deadline) {
			return false
		}
	}
}

func main() {
	runtime.LockOSThread()
	coInitializeEx.Call(0, 2) // the folder picker needs this
	debug.SetGCPercent(15)    // the buffer is large and long-lived: keep overhead low
	updated := len(os.Args) > 1 && os.Args[1] == "--updated"
	if !singleInstance(updated) {
		// Already running: bring that one's window up instead.
		pAllowSetFg.Call(0xFFFFFFFF)
		if h, _, _ := pFindWindow.Call(w(oldName+"Window"), 0); h != 0 {
			pPostMessage.Call(h, wmShow, 0, 0)
		}
		return
	}
	dir, _ := os.UserConfigDir()
	dir = settingsDir(dir)
	os.MkdirAll(dir, 0o755)
	app.cfgPath, app.logPath = filepath.Join(dir, "settings.json"), filepath.Join(dir, "log.txt")
	editor.projectFile = filepath.Join(dir, "unfinished-edit.json")
	log.SetOutput(&cappedLog{path: app.logPath})
	log.Print("---- started")
	leftover := siblingPath("old") // worked out before the app takes its new name
	takeNewName()
	var err error
	if app.cfg, err = loadConfig(app.cfgPath); err != nil {
		msgBox("settings.json couldn't be read, so default settings are in use.\n\n"+err.Error(), 0x30)
	}
	app.stampConfig()
	loadPlacement()
	for _, dir := range []string{app.cfg.OutputFolder, app.cfg.TrimFolder} {
		left, _ := os.ReadDir(dir)
		for _, d := range left { // unfinished saves from a crash or forced restart
			if d.IsDir() && strings.HasPrefix(d.Name(), ".saving-") {
				os.RemoveAll(filepath.Join(dir, d.Name()))
			}
		}
	}
	os.RemoveAll(trackDir())
	defer os.RemoveAll(trackDir()) // sound copied out for the editor
	if app.ffmpeg = findFFmpeg(app.cfg); app.ffmpeg == "" && !offerFFmpeg() {
		return
	}
	app.publish()
	app.text.Store("Starting…")
	if len(os.Args) > 1 && os.Args[1] == "--check" { // console-free self test
		app.startEngine()
		time.Sleep(8 * time.Second)
		f, err := app.engine.save(nil)
		log.Printf("check: %v %v", f, err)
		app.stopEngine()
		return
	}
	app.createWindow()
	app.addIcon()
	refreshStartup()
	app.registerHotkey()
	app.startEngine()
	quiet := len(os.Args) > 1 && os.Args[1] == "--tray" // started with Windows
	if updated {
		log.Print("update: done")
		page.set(func(p *pageInfo) { p.Updated = true })
		if len(os.Args) > 2 {
			editor.keep = os.Args[2]
		}
	}
	if _, err := editor.url(); err != nil {
		log.Printf("window: %v", err)
	}
	if editor.keep != "" {
		go func() { // the open window reconnects by itself; if it's gone, open one
			time.Sleep(6 * time.Second)
			if !editor.windowSeen() {
				pPostMessage.Call(app.hwnd, wmShow, 0, 0)
			}
		}()
	} else if !quiet {
		app.showWindow()
	}
	go removeOldVersion(leftover)
	go watchReleases()
	if quiet && app.hotkeyOK.Load() {
		app.balloon("Running in the background", "Press "+app.cfg.Hotkey+" to save the last "+dur(app.cfg.BufferSeconds)+".")
	}
	go app.watchConfig()
	var m [8]uint64
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslate.Call(uintptr(unsafe.Pointer(&m)))
		pDispatch.Call(uintptr(unsafe.Pointer(&m)))
	}
	app.stopEngine()
	for i := 0; i < 6000 && (app.saving.Load() || editor.busy()); i++ { // finish what is being saved
		time.Sleep(100 * time.Millisecond)
	}
	log.Print("---- quit")
}

func (a *App) startEngine() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.engine != nil {
		return
	}
	a.engine = &Engine{cfg: a.cfg, ffmpeg: a.ffmpeg, status: a.setStatus}
	a.engine.start()
	a.on.Store(true)
	pPostMessage.Call(a.hwnd, wmIcon, 0, 0)
}

func (a *App) stopEngine() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.engine != nil {
		a.engine.stop()
		a.engine = nil
		debug.FreeOSMemory()
	}
	a.on.Store(false)
	a.setStatus("Off, nothing is being captured")
}

func (a *App) setStatus(s string) {
	a.text.Store(s)
	if a.hwnd != 0 {
		pPostMessage.Call(a.hwnd, wmIcon, 0, 0)
	}
}

func (a *App) restart() {
	if a.on.Load() {
		a.stopEngine()
		a.startEngine()
	}
}

func (a *App) saveClip() {
	a.mu.Lock()
	e := a.engine
	a.mu.Unlock()
	if e == nil {
		a.balloon("Buffering is off", "Turn it on from the tray icon first.")
		return
	}
	if !a.saving.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.saving.Store(false)
		files, err := e.save(func() {
			if e.cfg.SoundOnSave {
				pBeep.Call(0x40)
			}
		})
		debug.FreeOSMemory()
		if err != nil {
			log.Printf("save: %v", err)
			page.set(func(p *pageInfo) { p.SaveError, p.SaveCount = err.Error(), p.SaveCount+1 })
			a.balloon("Clip not saved", err.Error())
			return
		}
		log.Printf("saved %v", files)
		last := files[len(files)-1]
		page.set(func(p *pageInfo) { p.Saved, p.SaveError, p.SaveCount = filepath.Base(last), "", p.SaveCount+1 })
		a.balloonFor(last, "Clip saved", filepath.Base(last)+"\nClick to show it in its folder.")
	}()
}

func (a *App) stampConfig() {
	if st, err := os.Stat(a.cfgPath); err == nil {
		a.cfgTime = st.ModTime()
	}
}

// change applies a menu choice: save it, then restart the buffer with it.
func (a *App) change(f func(*Config)) {
	f(&a.cfg)
	a.publish()
	if err := saveConfig(a.cfgPath, a.cfg); err != nil {
		log.Print(err)
	}
	a.stampConfig()
	a.restart()
}

// publish hands the editor, which runs on other threads, a copy of the settings.
func (a *App) publish() { a.live.Store(liveSettings{a.cfg, a.ffmpeg}) }

type liveSettings struct {
	cfg    Config
	ffmpeg string
}

var editor Editor

func init() { // here rather than in the declaration, as these refer back to editor
	editor.settings = func() (Config, string) {
		s := app.live.Load().(liveSettings)
		return s.cfg, s.ffmpeg
	}
	editor.reveal = revealFile
	editor.state = app.pageState
	editor.do = app.pageAction
}

func (a *App) openClips() {
	os.MkdirAll(a.cfg.OutputFolder, 0o755)
	openFolder(a.cfg.OutputFolder)
}

func (a *App) watchConfig() {
	last := a.cfgTime
	for {
		time.Sleep(2 * time.Second)
		if st, err := os.Stat(a.cfgPath); err == nil && !st.ModTime().Equal(last) {
			last = st.ModTime()
			pPostMessage.Call(a.hwnd, wmReload, 0, 0)
		}
	}
}

func (a *App) reload() {
	old := a.cfgTime
	a.stampConfig()
	if a.cfgTime.Equal(old) {
		return // our own write
	}
	c, err := loadConfig(a.cfgPath)
	if err != nil {
		a.balloon("Settings not applied", "settings.json has a mistake: "+err.Error())
		return
	}
	a.cfg = c
	if f := findFFmpeg(c); f != "" {
		a.ffmpeg = f
	}
	a.publish()
	a.registerHotkey()
	a.restart()
	if a.hotkeyOK.Load() {
		a.balloon("Settings applied", c.Hotkey+" saves the last "+dur(c.BufferSeconds)+".")
	}
}

// ---------- hotkey ----------

func parseHotkey(s string) (mod, vk uintptr, ok bool) {
	for _, p := range strings.Split(strings.ToUpper(strings.ReplaceAll(s, " ", "")), "+") {
		switch p {
		case "ALT":
			mod |= 1
		case "CTRL", "CONTROL":
			mod |= 2
		case "SHIFT":
			mod |= 4
		case "WIN":
			mod |= 8
		case "INSERT":
			vk = 0x2D
		case "HOME":
			vk = 0x24
		case "END":
			vk = 0x23
		case "PAGEUP":
			vk = 0x21
		case "PAGEDOWN":
			vk = 0x22
		case "PAUSE":
			vk = 0x13
		default:
			if n, err := strconv.Atoi(strings.TrimPrefix(p, "F")); len(p) > 1 && p[0] == 'F' && err == nil && n >= 1 && n <= 24 {
				vk = uintptr(0x6F + n)
			} else if len(p) == 1 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= '0' && p[0] <= '9') {
				vk = uintptr(p[0])
			} else {
				return 0, 0, false
			}
		}
	}
	return mod, vk, vk != 0
}

func (a *App) registerHotkey() { // must run on the window's thread
	pUnregisterHot.Call(a.hwnd, 1)
	mod, vk, ok := parseHotkey(a.cfg.Hotkey)
	if ok {
		r, _, _ := pRegisterHotKey.Call(a.hwnd, 1, mod|0x4000, vk)
		ok = r != 0
	}
	a.hotkeyOK.Store(ok)
	log.Printf("hotkey %s registered: %v", a.cfg.Hotkey, ok)
	if !ok {
		a.balloon("Hotkey "+a.cfg.Hotkey+" isn't available",
			"Another app (maybe ShadowPlay) is using it, or it's misspelled. Pick another in the Quipped window.")
	}
}

// ---------- tray ----------

type notifyData struct {
	size             uint32
	hwnd             uintptr
	id, flags, msg   uint32
	icon             uintptr
	tip              [128]uint16
	state, stateMask uint32
	info             [256]uint16
	version          uint32
	infoTitle        [64]uint16
	infoFlags        uint32
	guid             guid
	balloonIcon      uintptr
}

func put(dst []uint16, s string) {
	u := syscall.StringToUTF16(strings.ReplaceAll(s, "\x00", " "))
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-1] = 0
	}
	copy(dst, u)
}

func (a *App) notify(op uintptr, title, text string) {
	d := notifyData{hwnd: a.hwnd, id: 1, flags: 1 | 2 | 4, msg: wmTray, icon: a.icons[0]}
	d.size = uint32(unsafe.Sizeof(d))
	if a.on.Load() {
		d.icon = a.icons[1]
	}
	put(d.tip[:], appName+": "+a.text.Load().(string))
	if title != "" {
		d.flags |= 0x10
		d.infoFlags = 0x10 // no notification sound: it would be recorded
		put(d.infoTitle[:], title)
		put(d.info[:], text)
	}
	pNotifyIcon.Call(op, uintptr(unsafe.Pointer(&d)))
}

func (a *App) addIcon() { a.notify(0, "", "") }

func (a *App) balloon(title, text string) { a.balloonFor("", title, text) }

// balloonFor shows a pop-up that reveals file in its folder when clicked.
func (a *App) balloonFor(file, title, text string) {
	a.clickFile.Store(file)
	a.notify(1, title, text)
}

func (a *App) balloonClicked() {
	f, _ := a.clickFile.Load().(string)
	if f == "" {
		return
	}
	if _, err := os.Stat(f); err != nil { // moved or deleted since
		openFolder(filepath.Dir(f))
		return
	}
	revealFile(f)
}

func makeIcon(r, g, b byte) uintptr {
	const n = 32
	px := make([]byte, n*n*4)
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			dx, dy := float64(x)-15.5, float64(y)-15.5
			d := dx*dx + dy*dy
			i := (y*n + x) * 4
			switch {
			case d < 36: // centre dot
				px[i], px[i+1], px[i+2], px[i+3] = 255, 255, 255, 255
			case d < 225:
				px[i], px[i+1], px[i+2], px[i+3] = b, g, r, 255
			}
		}
	}
	mask := make([]byte, n*n/8)
	h, _, _ := pCreateIcon.Call(0, n, n, 1, 32, uintptr(unsafe.Pointer(&mask[0])), uintptr(unsafe.Pointer(&px[0])))
	return h
}

type wndClass struct {
	size, style        uint32
	proc               uintptr
	clsExtra, wndExtra int32
	inst, icon, cursor uintptr
	bg, menu, name     uintptr
	iconSm             uintptr
}

func (a *App) createWindow() {
	a.icons = [2]uintptr{makeIcon(130, 130, 130), makeIcon(225, 45, 60)}
	inst, _, _ := pModule.Call(0)
	c := wndClass{proc: syscall.NewCallback(wndProc), inst: inst, name: w(oldName + "Window")}
	c.size = uint32(unsafe.Sizeof(c))
	pRegisterClass.Call(uintptr(unsafe.Pointer(&c)))
	a.hwnd, _, _ = pCreateWindow.Call(0, w(oldName+"Window"), w(appName), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	t, _, _ := pRegMessage.Call(w("TaskbarCreated"))
	a.taskbar = uint32(t)
}

func wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch uint32(msg) {
	case 0x0312: // WM_HOTKEY
		app.saveClip()
	case wmTray:
		switch uint32(lp) & 0xffff {
		case 0x0202: // left click
			app.showWindow()
		case 0x0205: // right click
			app.menu()
		case 0x0405: // NIN_BALLOONUSERCLICK
			app.balloonClicked()
		}
	case wmIcon:
		app.notify(1, "", "")
	case wmCall:
		runCalls()
	case wmUpdate:
		app.finishUpdate()
	case wmShow:
		app.showWindow()
	case wmReload:
		app.reload()
	case 0x0010, 0x0016: // WM_CLOSE, or WM_ENDSESSION
		if uint32(msg) == 0x0016 {
			if wp == 0 {
				return 0
			}
			os.Remove(splitMarker()) // Windows is shutting down and won't wait for us
		}
		if !updating.busy {
			closeWindow()
		}
		app.notify(2, "", "")
		pPostQuit.Call(0)
	default:
		if app.taskbar != 0 && uint32(msg) == app.taskbar { // Explorer restarted
			app.addIcon()
			return 0
		}
		r, _, _ := pDefWindowProc.Call(hwnd, msg, wp, lp)
		return r
	}
	return 0
}

func (a *App) menu() {
	m, _, _ := pCreatePopupMenu.Call()
	defer pDestroyMenu.Call(m)
	sub, _, _ := pCreatePopupMenu.Call()
	add := func(menu uintptr, id int, text string, checked, disabled bool) {
		f := uintptr(0)
		if checked {
			f |= 8
		}
		if disabled {
			f |= 1
		}
		pAppendMenu.Call(menu, f, uintptr(id), w(text))
	}
	line := func() { pAppendMenu.Call(m, 0x800, 0, 0) }
	on := a.on.Load()
	add(m, 1, a.text.Load().(string), false, true)
	line()
	add(m, idSettings, "Open Quipped", false, false)
	label := "Save clip"
	if a.hotkeyOK.Load() {
		label += "\t" + a.cfg.Hotkey
	}
	add(m, idSave, label, false, !on)
	add(m, idToggle, "Keep buffering", on, false)
	for i, s := range lengths {
		add(sub, idLength+i, dur(s), s == a.cfg.BufferSeconds, false)
	}
	pAppendMenu.Call(m, 0x10, sub, w("Buffer length"))
	line()
	add(m, idSys, "Record system sound", a.cfg.SystemAudio, false)
	add(m, idMic, "Record microphone", a.cfg.Microphone, false)
	line()
	add(m, idFolder, "Open clips folder", false, false)
	add(m, idLog, "Open log", false, false)
	line()
	add(m, idQuit, "Quit", false, false)

	var pt [2]int32
	pCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForeground.Call(a.hwnd)
	id, _, _ := pTrackMenu.Call(m, 0x100|0x2, uintptr(pt[0]), uintptr(pt[1]), 0, a.hwnd, 0)
	pPostMessage.Call(a.hwnd, 0, 0, 0)
	switch id {
	case idSave:
		a.saveClip()
	case idToggle:
		if on {
			a.stopEngine()
		} else {
			a.startEngine()
		}
	case idSys:
		a.change(func(c *Config) { c.SystemAudio = !c.SystemAudio })
	case idMic:
		a.change(func(c *Config) { c.Microphone = !c.Microphone })
	case idFolder:
		a.openClips()
	case idSettings:
		app.showWindow()
	case idLog:
		open("notepad.exe", `"`+a.logPath+`"`)
	case idQuit:
		pPostMessage.Call(a.hwnd, 0x0010, 0, 0)
	default:
		if i := int(id) - idLength; i >= 0 && i < len(lengths) {
			a.change(func(c *Config) { c.BufferSeconds = lengths[i] })
		}
	}
}

func open(file, args string) {
	pShellExecute.Call(0, w("open"), w(file), w(args), 0, 1)
}

// ---------- start with Windows (current user only) ----------

const (
	hkcu   = uintptr(0x80000001)
	runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
)

func startupOn() bool {
	r, _, _ := pRegGet.Call(hkcu, w(runKey), w(appName), 2, 0, 0, 0)
	return r == 0
}

// refreshStartup repoints an existing startup entry if the app has been moved.
func refreshStartup() {
	if startupOn() {
		setStartup(true)
	}
}

func setStartup(on bool) {
	if !on {
		pRegDel.Call(hkcu, w(runKey), w(appName))
		return
	}
	v := syscall.StringToUTF16(`"` + appPath() + `" --tray`)
	pRegSet.Call(hkcu, w(runKey), w(appName), 1, uintptr(unsafe.Pointer(&v[0])), uintptr(len(v)*2))
}

// ---------- FFmpeg ----------

func findFFmpeg(c Config) string {
	var cand []string
	if c.FFmpegPath != "" {
		cand = append(cand, c.FFmpegPath)
	}
	if exe, err := os.Executable(); err == nil {
		cand = append(cand, filepath.Join(filepath.Dir(exe), "ffmpeg.exe"))
	}
	if p, err := exec.LookPath("ffmpeg.exe"); err == nil {
		cand = append(cand, p)
	}
	wg := filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet")
	cand = append(cand, filepath.Join(wg, "Links", "ffmpeg.exe"))
	g, _ := filepath.Glob(filepath.Join(wg, "Packages", "Gyan.FFmpeg*", "*", "bin", "ffmpeg.exe"))
	cand = append(cand, g...)
	for _, p := range cand {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		cmd := exec.Command(p, "-hide_banner", "-filters")
		hide(cmd)
		if out, _ := cmd.Output(); strings.Contains(string(out), "ddagrab") {
			log.Printf("using %s", p)
			return p
		}
		log.Printf("%s is too old (no ddagrab)", p)
	}
	return ""
}

func offerFFmpeg() bool {
	if msgBox("Quipped needs FFmpeg (6.0 or newer) to capture and encode video, and it wasn't found.\n\n"+
		"Install it now with Windows' package manager (winget)?", 4|0x20) != 6 {
		return false
	}
	cmd := exec.Command("winget", "install", "--id", "Gyan.FFmpeg", "-e", "--source", "winget")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x10} // visible console
	err := cmd.Run()
	if app.ffmpeg = findFFmpeg(app.cfg); app.ffmpeg != "" {
		return true
	}
	msgBox(fmt.Sprintf("FFmpeg still wasn't found (%v).\n\nYou can also download it from ffmpeg.org and put ffmpeg.exe next to Quipped.exe.", err), 0x30)
	return false
}
