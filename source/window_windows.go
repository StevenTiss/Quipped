package main

// Remembers the main window's size and place. The window belongs to the
// browser, which only honours a size when it isn't already running, so
// Quipped reads and sets it directly.

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

var (
	pGetPlacement  = user32.NewProc("GetWindowPlacement")
	pGetWindowRect = user32.NewProc("GetWindowRect")
	pSetWindowPos  = user32.NewProc("SetWindowPos")
	pIsVisible     = user32.NewProc("IsWindowVisible")
	pShowWindow    = user32.NewProc("ShowWindow")
	pIsZoomed      = user32.NewProc("IsZoomed")
	pWindowDPI     = user32.NewProc("GetDpiForWindow")
	pMonitorOf     = user32.NewProc("MonitorFromWindow")
	pMonitorInfo   = user32.NewProc("GetMonitorInfoW")
	pKeyState      = user32.NewProc("GetAsyncKeyState")
	pMonitorRect   = user32.NewProc("MonitorFromRect")
	pThreadDPI     = user32.NewProc("SetThreadDpiAwarenessContext")
)

type rect struct{ Left, Top, Right, Bottom int32 }

func (r rect) ok() bool { return r.Right-r.Left >= 300 && r.Bottom-r.Top >= 200 }

type placement struct {
	Rect      rect `json:"rect"` // where it sits when not maximised
	Maximised bool `json:"maximised"`
}

var window struct {
	sync.Mutex
	saved   placement
	trayed  time.Time // when it was minimised to the tray; zero if it isn't there
	growing bool      // waiting for the mouse, then going back to the minimum size
	placing bool      // being put back: don't record the browser's own choice
}

func windowFile() string { return filepath.Join(filepath.Dir(app.cfgPath), "window.json") }

func loadPlacement() {
	b, err := os.ReadFile(windowFile())
	var p placement
	if err == nil && json.Unmarshal(b, &p) == nil && p.Rect.ok() {
		window.saved = p
	}
}

// realPixels makes window coordinates exact on mixed-scaling setups.
func realPixels() func() {
	runtime.LockOSThread()
	if pThreadDPI.Find() != nil {
		return runtime.UnlockOSThread
	}
	old, _, _ := pThreadDPI.Call(^uintptr(3)) // per-monitor aware, version 2
	return func() {
		if old != 0 {
			pThreadDPI.Call(old)
		}
		runtime.UnlockOSThread()
	}
}

func findWindow() uintptr {
	h, _, _ := pFindWindow.Call(w("Chrome_WidgetWin_1"), w(appName))
	return h
}

// recordWindow runs whenever the page checks in, and just after a resize.
func recordWindow() {
	window.Lock()
	defer window.Unlock()
	h := findWindow()
	if h == 0 || window.placing {
		return
	}
	if v, _, _ := pIsVisible.Call(h); v == 0 { // in the tray, or on its way out
		return
	}
	defer realPixels()()
	var wp struct {
		size, flags, show uint32
		min, max          [2]int32
		normal            rect
	}
	wp.size = uint32(unsafe.Sizeof(wp))
	if r, _, _ := pGetPlacement.Call(h, uintptr(unsafe.Pointer(&wp))); r == 0 {
		return
	}
	p := window.saved
	switch wp.show {
	case 2, 6, 7: // minimised: keep the saved size
		if app.live.Load().(liveSettings).cfg.MinimizeToTray {
			toTray(h)
		}
		return
	case 3:
		p.Maximised = true
		var now rect
		pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&now)))
		if wp.normal.ok() && wp.normal != now { // else it isn't the un-maximised size
			p.Rect = wp.normal
		}
	default: // the actual rectangle, which is also right for snapped windows
		p.Maximised = false
		pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&p.Rect)))
	}
	if !p.Maximised && keepMinimum(h, p.Rect) {
		return
	}
	if p == window.saved || !p.Rect.ok() {
		return
	}
	window.saved = p
	b, _ := json.Marshal(p)
	if err := os.WriteFile(windowFile(), b, 0o644); err != nil {
		log.Printf("window size: %v", err)
	}
}

// placeWindow waits for the window that was just opened and puts it back.
func placeWindow() {
	window.Lock()
	p := window.saved
	busy := window.placing
	window.placing = window.placing || p.Rect.ok()
	window.Unlock()
	if busy || !p.Rect.ok() {
		return
	}
	go func() {
		defer func() { window.Lock(); window.placing = false; window.Unlock() }()
		for i := 0; i < 300; i++ {
			time.Sleep(50 * time.Millisecond)
			h := findWindow()
			if h == 0 {
				continue
			}
			if v, _, _ := pIsVisible.Call(h); v == 0 {
				continue
			}
			defer realPixels()()
			// A window still being created can undo this, so check that it held.
			for try, held := 0, 0; try < 12 && held < 2; try++ {
				if p.appliedTo(h) {
					held++
				} else {
					held = 0
					p.apply(h)
				}
				time.Sleep(200 * time.Millisecond)
			}
			return
		}
	}()
}

func onScreen(r rect) bool {
	m, _, _ := pMonitorRect.Call(uintptr(unsafe.Pointer(&r)), 0)
	return m != 0
}

func (p placement) appliedTo(h uintptr) bool {
	z, _, _ := pIsZoomed.Call(h)
	if p.Maximised || z != 0 {
		return p.Maximised == (z != 0)
	}
	var r rect
	pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&r)))
	if !onScreen(p.Rect) {
		return r.Right-r.Left == p.Rect.Right-p.Rect.Left && r.Bottom-r.Top == p.Rect.Bottom-p.Rect.Top
	}
	return r == p.Rect
}

func (p placement) apply(h uintptr) {
	if z, _, _ := pIsZoomed.Call(h); z != 0 {
		pShowWindow.Call(h, 9)
	}
	flags := uintptr(0x4 | 0x10) // keep stacking order, don't take focus
	if !onScreen(p.Rect) {
		flags |= 0x2 // that monitor is gone: restore the size only
	}
	r := p.Rect
	pSetWindowPos.Call(h, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), flags)
	if p.Maximised {
		pShowWindow.Call(h, 3)
	}
}

// The page's smallest working size plus the window's own edges and title bar,
// before display scaling.
const minWidth, minHeight = 1100 + 16, 764 + 40

// minimum returns the smallest size for this window, and the usable part of
// the screen it is on.
func minimum(h uintptr) (width, height int32, work rect) {
	scale := 1.0
	if pWindowDPI.Find() == nil {
		if d, _, _ := pWindowDPI.Call(h); d != 0 {
			scale = float64(d) / 96
		}
	}
	width, height = int32(minWidth*scale), int32(minHeight*scale)
	var mi struct {
		size       uint32
		full, work rect
		flags      uint32
	}
	mi.size = uint32(unsafe.Sizeof(mi))
	m, _, _ := pMonitorOf.Call(h, 2)
	if r, _, _ := pMonitorInfo.Call(m, uintptr(unsafe.Pointer(&mi))); r != 0 {
		work = mi.work
		if w := work.Right - work.Left; width > w {
			width = w
		}
		if t := work.Bottom - work.Top; height > t {
			height = t
		}
	}
	return
}

// keepMinimum reports whether the window is too small, and if so grows it once
// the mouse is released. Only a window's own program can stop it being dragged
// smaller in the first place. The caller holds the lock.
func keepMinimum(h uintptr, now rect) bool {
	width, height, _ := minimum(h)
	if now.Right-now.Left >= width && now.Bottom-now.Top >= height {
		return false
	}
	if window.growing {
		return true
	}
	window.growing = true
	last := window.saved.Rect
	go func() {
		defer func() { window.Lock(); window.growing = false; window.Unlock() }()
		defer realPixels()()
		for i := 0; i < 4000 && mouseDown(); i++ {
			time.Sleep(15 * time.Millisecond)
		}
		if z, _, _ := pIsZoomed.Call(h); z != 0 {
			return
		}
		if min, _, _ := pIsIconic.Call(h); min != 0 {
			return
		}
		var r rect
		if ok, _, _ := pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&r))); ok == 0 {
			return
		}
		width, height, work := minimum(h)
		r = r.grown(width, height, last, work)
		pSetWindowPos.Call(h, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x4|0x10)
	}()
	return true
}

func mouseDown() bool {
	l, _, _ := pKeyState.Call(1)
	r, _, _ := pKeyState.Call(2) // for swapped buttons
	return (l|r)&0x8000 != 0
}

// grown is r made at least width by height. The side that wasn't dragged stays
// put, and the result is kept on the screen.
func (r rect) grown(width, height int32, last, work rect) rect {
	if r.Right-r.Left < width {
		if r.Right == last.Right && r.Left != last.Left {
			r.Left = r.Right - width
		} else {
			r.Right = r.Left + width
		}
	}
	if r.Bottom-r.Top < height {
		if r.Bottom == last.Bottom && r.Top != last.Top {
			r.Top = r.Bottom - height
		} else {
			r.Bottom = r.Top + height
		}
	}
	if work != (rect{}) {
		if d := r.Right - work.Right; d > 0 {
			r.Left, r.Right = r.Left-d, r.Right-d
		}
		if d := work.Left - r.Left; d > 0 {
			r.Left, r.Right = r.Left+d, r.Right+d
		}
		if d := r.Bottom - work.Bottom; d > 0 {
			r.Top, r.Bottom = r.Top-d, r.Bottom-d
		}
		if d := work.Top - r.Top; d > 0 {
			r.Top, r.Bottom = r.Top+d, r.Bottom+d
		}
	}
	return r
}

// ---------- tray and closing ----------

// toTray hides the minimised window, leaving only the tray icon. The caller
// holds the lock.
func toTray(h uintptr) {
	pShowAsync.Call(h, 0)
	window.trayed = time.Now()
	trayTip()
}

// trayTip explains, just once, where the app went.
func trayTip() {
	tip := filepath.Join(filepath.Dir(app.cfgPath), "tray-tip-shown")
	if _, err := os.Stat(tip); err != nil {
		os.WriteFile(tip, nil, 0o644)
		app.balloon("Quipped is still running", "It's in the system tray. Click the icon to bring it back.")
	}
}

func minimised() bool {
	r, _, _ := pIsIconic.Call(findWindow())
	return r != 0
}

// inTray is how many seconds the window has been in the tray, or 0.
func inTray() int {
	window.Lock()
	defer window.Unlock()
	if window.trayed.IsZero() {
		return 0
	}
	return int(time.Since(window.trayed).Seconds()) + 1
}

func leftTray() { window.Lock(); window.trayed = time.Time{}; window.Unlock() }

// closeWindow closes the browser window without that counting as quitting.
func closeWindow() {
	if h := findWindow(); h != 0 {
		pPostMessage.Call(h, 0x0010, 0, 0)
	}
}

var parked atomic.Bool

// pageClosed runs when the page goes away. That's the X, unless Quipped
// closed it to save memory, or it was only a reload and is soon back. The X
// can't be stopped from closing the browser's window, but Quipped itself stays
// in the tray, if that's on, and its icon opens a new window.
func pageClosed(page string) {
	if parked.Swap(false) {
		leftTray()
		return
	}
	gone := time.Now()
	go func() {
		for i := 0; i < 40; i++ {
			time.Sleep(250 * time.Millisecond)
			if editor.replaced(page, gone) {
				return
			}
			if i >= 6 && findWindow() == 0 {
				if app.live.Load().(liveSettings).cfg.MinimizeToTray {
					leftTray() // there's no hidden window to bring back
					trayTip()
					return
				}
				log.Print("window closed: quitting")
				pPostMessage.Call(app.hwnd, 0x0010, 0, 0)
				return
			}
		}
	}()
}
