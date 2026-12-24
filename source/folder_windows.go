package main

// Opens folders in front of the main window. That window belongs to the
// browser, so Windows treats Quipped as a background app and would leave
// anything it opens behind.

import (
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	pFindWindowEx = user32.NewProc("FindWindowExW")
	pWindowText   = user32.NewProc("GetWindowTextW")
	pWindowThread = user32.NewProc("GetWindowThreadProcessId")
	pAttachInput  = user32.NewProc("AttachThreadInput")
	pBringToTop   = user32.NewProc("BringWindowToTop")
	pIsHung       = user32.NewProc("IsHungAppWindow")
	pPeekMessage  = user32.NewProc("PeekMessageW")
	pThisThread   = kernel32.NewProc("GetCurrentThreadId")
)

func openFolder(dir string) { openInFront(dir, dir, "") }

func revealFile(f string) { openInFront(filepath.Dir(f), "explorer.exe", `/select,"`+f+`"`) }

func openInFront(dir, target, args string) {
	before := map[uintptr]bool{}
	for _, h := range explorerWindows() {
		before[h] = true
	}
	open(target, args)
	name := strings.ToLower(filepath.Base(dir))
	go func() {
		for i := 0; i < 60; i++ {
			time.Sleep(100 * time.Millisecond)
			for _, h := range explorerWindows() {
				// A new window, or after a moment, one already showing the folder.
				if v, _, _ := pIsVisible.Call(h); v != 0 && (!before[h] || i >= 12 && strings.Contains(strings.ToLower(windowTitle(h)), name)) {
					bringToFront(h)
					return
				}
			}
		}
	}()
}

// explorerWindows lists File Explorer's windows, front to back.
func explorerWindows() (list []uintptr) {
	h := uintptr(0)
	for len(list) < 200 {
		h, _, _ = pFindWindowEx.Call(0, h, w("CabinetWClass"), 0)
		if h == 0 {
			break
		}
		list = append(list, h)
	}
	return list
}

func windowTitle(h uintptr) string {
	var b [512]uint16
	pWindowText.Call(h, uintptr(unsafe.Pointer(&b)), uintptr(len(b)))
	return syscall.UTF16ToString(b[:])
}

func bringToFront(h uintptr) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if min, _, _ := pIsIconic.Call(h); min != 0 {
		pShowAsync.Call(h, 9)
	}
	// Focus normally goes only to a program that already has it, so join the
	// input of the one that does while asking.
	var m [8]uint64
	pPeekMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 0) // gives this thread an input queue
	me, _, _ := pThisThread.Call()
	fg, _, _ := pForeground.Call()
	them := uintptr(0)
	if hung, _, _ := pIsHung.Call(fg); fg != 0 && hung == 0 {
		them, _, _ = pWindowThread.Call(fg, 0)
	}
	joined := uintptr(0)
	if them != 0 && them != me {
		joined, _, _ = pAttachInput.Call(me, them, 1)
	}
	pBringToTop.Call(h)
	pSetForeground.Call(h)
	if joined != 0 {
		pAttachInput.Call(me, them, 0)
	}
	// Whatever happened to the focus, put it on top: raise it above everything,
	// then straight back to an ordinary window.
	const keep = 0x1 | 0x2 | 0x40 | 0x4000 // same size and place, shown, don't wait
	pSetWindowPos.Call(h, ^uintptr(0), 0, 0, 0, 0, keep)
	pSetWindowPos.Call(h, ^uintptr(1), 0, 0, 0, 0, keep)
}
