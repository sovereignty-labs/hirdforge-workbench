//go:build windows

package main

import (
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	wsPopup        = 0x80000000
	wsVisible      = 0x10000000
	wsExTopmost    = 0x00000008
	wsExToolWindow = 0x00000080

	csHRedraw = 0x0002
	csVRedraw = 0x0001

	wmDestroy     = 0x0002
	wmPaint       = 0x000F
	wmClose       = 0x0010
	wmEraseBkgnd  = 0x0014
	wmTimer       = 0x0113
	splashTimerID = 1

	swShowNormal = 1

	spiGetWorkArea = 0x0030
	smCXScreen     = 0
	smCYScreen     = 1
	idcArrow       = 32512

	logPixelsX        = 88
	transparentBkMode = 1
	nullPenStock      = 8

	fwNormal   = 400
	fwSemiBold = 600

	defaultCharset    = 1
	outDefaultPrecis  = 0
	clipDefaultPrecis = 0
	clearTypeQuality  = 5
	defaultPitch      = 0

	dtCenter     = 0x00000001
	dtVCenter    = 0x00000004
	dtWordBreak  = 0x00000010
	dtSingleLine = 0x00000020
	dtNoPrefix   = 0x00000800
)

var (
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	// user32 procs (user32 DLL is declared in main_windows.go)
	setProcessDPIAware    = user32.NewProc("SetProcessDPIAware")
	registerClassExW      = user32.NewProc("RegisterClassExW")
	createWindowExW       = user32.NewProc("CreateWindowExW")
	defWindowProcW        = user32.NewProc("DefWindowProcW")
	showWindow            = user32.NewProc("ShowWindow")
	updateWindow          = user32.NewProc("UpdateWindow")
	destroyWindow         = user32.NewProc("DestroyWindow")
	postQuitMessage       = user32.NewProc("PostQuitMessage")
	postMessageW          = user32.NewProc("PostMessageW")
	getMessageW           = user32.NewProc("GetMessageW")
	translateMessage      = user32.NewProc("TranslateMessage")
	dispatchMessageW      = user32.NewProc("DispatchMessageW")
	beginPaint            = user32.NewProc("BeginPaint")
	endPaint              = user32.NewProc("EndPaint")
	fillRect              = user32.NewProc("FillRect")
	frameRect             = user32.NewProc("FrameRect")
	drawTextW             = user32.NewProc("DrawTextW")
	invalidateRect        = user32.NewProc("InvalidateRect")
	setTimer              = user32.NewProc("SetTimer")
	killTimer             = user32.NewProc("KillTimer")
	loadCursorW           = user32.NewProc("LoadCursorW")
	systemParametersInfoW = user32.NewProc("SystemParametersInfoW")
	getSystemMetrics      = user32.NewProc("GetSystemMetrics")
	getDC                 = user32.NewProc("GetDC")
	releaseDC             = user32.NewProc("ReleaseDC")
	enumWindows           = user32.NewProc("EnumWindows")
	isWindowVisible       = user32.NewProc("IsWindowVisible")
	getWindowThreadProcID = user32.NewProc("GetWindowThreadProcessId")
	getWindowTextW        = user32.NewProc("GetWindowTextW")
	getWindowRect         = user32.NewProc("GetWindowRect")
	getClientRect         = user32.NewProc("GetClientRect")

	// gdi32 procs
	createSolidBrush = gdi32.NewProc("CreateSolidBrush")
	deleteObject     = gdi32.NewProc("DeleteObject")
	selectObject     = gdi32.NewProc("SelectObject")
	getStockObject   = gdi32.NewProc("GetStockObject")
	polygon          = gdi32.NewProc("Polygon")
	createFontW      = gdi32.NewProc("CreateFontW")
	setBkMode        = gdi32.NewProc("SetBkMode")
	setTextColor     = gdi32.NewProc("SetTextColor")
	getDeviceCaps    = gdi32.NewProc("GetDeviceCaps")

	// kernel32 procs
	getModuleHandleW = kernel32.NewProc("GetModuleHandleW")
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     syscall.Handle
	hIcon         syscall.Handle
	hCursor       syscall.Handle
	hbrBackground syscall.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       syscall.Handle
}

type winPoint struct {
	x int32
	y int32
}

type winRect struct {
	left   int32
	top    int32
	right  int32
	bottom int32
}

type winMsg struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       winPoint
	lPrivate uint32
}

type paintStruct struct {
	hdc         uintptr
	fErase      int32
	rcPaint     winRect
	fRestore    int32
	fIncUpdate  int32
	rgbReserved [32]byte
}

// splashState holds UI-thread state for the active Forge-at-Night splash window
// and atomic coordination fields updated by the launcher goroutine.
type splashState struct {
	hwnd      uintptr
	dpi       int32
	startTime time.Time
	subtitle  string

	bgBrush      uintptr
	borderBrush  uintptr
	diamondBrush uintptr
	titleFont    uintptr
	subFont      uintptr

	electronPID   uint32 // atomic
	started       int32  // atomic (1 once cmd.Start has returned)
	exitedAtUnixN int64  // atomic (0 while running, UnixNano once cmd.Wait returns)
	startFailed   int32  // atomic (1 if cmd.Start failed)
	startErrMu    sync.Mutex
	startErr      error

	// Single-UI-thread scratch fields for EnumWindows callback.
	enumTargetPID uint32
	enumFound     bool
}

var (
	activeSplash  *splashState
	callbackOnce  sync.Once
	wndProcCB     uintptr
	enumWindowsCB uintptr
)

func initCallbacks() {
	callbackOnce.Do(func() {
		wndProcCB = syscall.NewCallback(splashWndProc)
		enumWindowsCB = syscall.NewCallback(splashEnumWindowsProc)
	})
}

func scaleDPI(logical, dpi int32) int32 {
	if dpi <= 0 {
		dpi = 96
	}
	return (logical*dpi + 48) / 96
}

func querySystemDPI() int32 {
	dc, _, _ := getDC.Call(0)
	if dc == 0 {
		return 96
	}
	defer releaseDC.Call(0, dc)
	dpi, _, _ := getDeviceCaps.Call(dc, logPixelsX)
	if dpi < 72 || dpi > 576 {
		return 96
	}
	return int32(dpi)
}

func primaryWorkArea() winRect {
	var r winRect
	ok, _, _ := systemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&r)), 0)
	if ok != 0 && r.right > r.left && r.bottom > r.top {
		return r
	}
	cx, _, _ := getSystemMetrics.Call(smCXScreen)
	cy, _, _ := getSystemMetrics.Call(smCYScreen)
	if cx == 0 {
		cx = 1280
	}
	if cy == 0 {
		cy = 800
	}
	return winRect{left: 0, top: 0, right: int32(cx), bottom: int32(cy)}
}

func createSplashFont(pixelHeight int32, weight int32) uintptr {
	face, err := syscall.UTF16PtrFromString("Segoe UI")
	if err != nil {
		return 0
	}
	h, _, _ := createFontW.Call(
		uintptr(int32(-pixelHeight)),
		0,
		0,
		0,
		uintptr(weight),
		0,
		0,
		0,
		defaultCharset,
		outDefaultPrecis,
		clipDefaultPrecis,
		clearTypeQuality,
		defaultPitch,
		uintptr(unsafe.Pointer(face)),
	)
	return h
}

func (s *splashState) initGDI() {
	// Forge-at-Night palette (Win32 COLORREF = 0x00BBGGRR):
	//   bg      #141D20 -> 0x00201D14
	//   border  #273A3B -> 0x003B3A27
	//   diamond #31E0A3 -> 0x00A3E031
	s.bgBrush, _, _ = createSolidBrush.Call(uintptr(rgbToColorRef(0x14, 0x1D, 0x20)))
	s.borderBrush, _, _ = createSolidBrush.Call(uintptr(rgbToColorRef(0x27, 0x3A, 0x3B)))
	s.diamondBrush, _, _ = createSolidBrush.Call(uintptr(rgbToColorRef(0x31, 0xE0, 0xA3)))
	s.titleFont = createSplashFont(scaleDPI(20, s.dpi), fwSemiBold)
	s.subFont = createSplashFont(scaleDPI(14, s.dpi), fwNormal)
}

func (s *splashState) cleanupGDI() {
	for _, h := range []uintptr{s.bgBrush, s.borderBrush, s.diamondBrush, s.titleFont, s.subFont} {
		if h != 0 {
			_, _, _ = deleteObject.Call(h)
		}
	}
	s.bgBrush = 0
	s.borderBrush = 0
	s.diamondBrush = 0
	s.titleFont = 0
	s.subFont = 0
}

func (s *splashState) paint(hwnd uintptr) {
	var ps paintStruct
	hdc, _, _ := beginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	if hdc == 0 {
		return
	}
	defer endPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

	var cr winRect
	_, _, _ = getClientRect.Call(hwnd, uintptr(unsafe.Pointer(&cr)))
	w := cr.right - cr.left
	if w <= 0 {
		w = scaleDPI(splashLogicalWidth, s.dpi)
	}

	// Background #141D20 + 1px border #273A3B.
	if s.bgBrush != 0 {
		_, _, _ = fillRect.Call(hdc, uintptr(unsafe.Pointer(&cr)), s.bgBrush)
	}
	if s.borderBrush != 0 {
		_, _, _ = frameRect.Call(hdc, uintptr(unsafe.Pointer(&cr)), s.borderBrush)
	}

	// Crisp teal #31E0A3 Hirdforge diamond polygon centered near the top.
	cx := w / 2
	cy := scaleDPI(62, s.dpi)
	radius := scaleDPI(20, s.dpi)
	pts := [4]winPoint{
		{x: cx, y: cy - radius},
		{x: cx + radius, y: cy},
		{x: cx, y: cy + radius},
		{x: cx - radius, y: cy},
	}
	nullPen, _, _ := getStockObject.Call(nullPenStock)
	oldPen, _, _ := selectObject.Call(hdc, nullPen)
	oldBrush, _, _ := selectObject.Call(hdc, s.diamondBrush)
	_, _, _ = polygon.Call(hdc, uintptr(unsafe.Pointer(&pts[0])), 4)
	if oldBrush != 0 {
		_, _, _ = selectObject.Call(hdc, oldBrush)
	}
	if oldPen != 0 {
		_, _, _ = selectObject.Call(hdc, oldPen)
	}

	_, _, _ = setBkMode.Call(hdc, transparentBkMode)

	// Title (#E6EFEF -> 0x00EFEFE6).
	padX := scaleDPI(24, s.dpi)
	titleRect := winRect{
		left:   padX,
		top:    scaleDPI(102, s.dpi),
		right:  w - padX,
		bottom: scaleDPI(136, s.dpi),
	}
	var oldFont uintptr
	if s.titleFont != 0 {
		oldFont, _, _ = selectObject.Call(hdc, s.titleFont)
	}
	_, _, _ = setTextColor.Call(hdc, uintptr(rgbToColorRef(0xE6, 0xEF, 0xEF)))
	if titlePtr, err := syscall.UTF16PtrFromString(splashTitleText); err == nil {
		_, _, _ = drawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(titlePtr)),
			^uintptr(0),
			uintptr(unsafe.Pointer(&titleRect)),
			dtCenter|dtSingleLine|dtVCenter|dtNoPrefix,
		)
	}

	// Subtitle (#8CA1A6 -> 0x00A6A18C).
	subRect := winRect{
		left:   padX,
		top:    scaleDPI(142, s.dpi),
		right:  w - padX,
		bottom: scaleDPI(192, s.dpi),
	}
	if s.subFont != 0 {
		_, _, _ = selectObject.Call(hdc, s.subFont)
	}
	_, _, _ = setTextColor.Call(hdc, uintptr(rgbToColorRef(0x8C, 0xA1, 0xA6)))
	if subPtr, err := syscall.UTF16PtrFromString(s.subtitle); err == nil {
		_, _, _ = drawTextW.Call(
			hdc,
			uintptr(unsafe.Pointer(subPtr)),
			^uintptr(0),
			uintptr(unsafe.Pointer(&subRect)),
			dtCenter|dtWordBreak|dtNoPrefix,
		)
	}

	if oldFont != 0 {
		_, _, _ = selectObject.Call(hdc, oldFont)
	}
}

func (s *splashState) hasWorkbenchWindow(targetPID uint32) bool {
	s.enumTargetPID = targetPID
	s.enumFound = false
	_, _, _ = enumWindows.Call(enumWindowsCB, 0)
	return s.enumFound
}

func splashEnumWindowsProc(hwnd, _ uintptr) uintptr {
	s := activeSplash
	if s == nil || hwnd == s.hwnd {
		return 1
	}
	vis, _, _ := isWindowVisible.Call(hwnd)
	if vis == 0 {
		return 1
	}

	// Match 1: visible top-level window belonging to our spawned electron.exe PID
	// (with non-zero window bounds so 0x0 hidden helper windows don't dismiss early).
	if s.enumTargetPID != 0 {
		var pid uint32
		_, _, _ = getWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == s.enumTargetPID {
			var r winRect
			ok, _, _ := getWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
			if ok == 0 || (r.right-r.left > 0 && r.bottom-r.top > 0) {
				s.enumFound = true
				return 0
			}
		}
	}

	// Match 2: visible top-level window titled "Hirdforge Workbench..." (covers
	// single-instance handoff to an existing Workbench window too).
	var buf [256]uint16
	n, _, _ := getWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n > 0 {
		if isWorkbenchWindowTitle(syscall.UTF16ToString(buf[:n])) {
			s.enumFound = true
			return 0
		}
	}
	return 1
}

func (s *splashState) onTimer(hwnd uintptr) {
	elapsed := time.Since(s.startTime)

	// Update subtitle after 5 seconds and repaint.
	nextSub := splashSubtitleForElapsed(elapsed)
	if nextSub != s.subtitle {
		s.subtitle = nextSub
		_, _, _ = invalidateRect.Call(hwnd, 0, 0)
	}

	// Abort immediately if spawning electron.exe failed.
	if atomic.LoadInt32(&s.startFailed) != 0 {
		_, _, _ = destroyWindow.Call(hwnd)
		return
	}

	// Exit 1: visible Workbench / Electron window appeared (only after cmd.Start
	// has returned so a single-instance / deep-link launch always spawns Electron).
	if atomic.LoadInt32(&s.started) != 0 {
		pid := atomic.LoadUint32(&s.electronPID)
		if s.hasWorkbenchWindow(pid) {
			_, _, _ = destroyWindow.Call(hwnd)
			return
		}
	}

	// Exit 2: spawned electron.exe exited (e.g. single-instance handoff or fast exit).
	// Give any existing Hirdforge Workbench window up to 1.5s to focus, then dismiss.
	if exitedAt := atomic.LoadInt64(&s.exitedAtUnixN); exitedAt != 0 {
		if time.Since(time.Unix(0, exitedAt)) >= splashExitGrace {
			_, _, _ = destroyWindow.Call(hwnd)
			return
		}
	}

	// Exit 3: hard 90-second safety cap (never hang forever).
	if elapsed >= splashMaxWait {
		_, _, _ = destroyWindow.Call(hwnd)
		return
	}
}

func splashWndProc(hwnd, message, wParam, lParam uintptr) uintptr {
	s := activeSplash
	switch message {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		if s != nil {
			s.paint(hwnd)
			return 0
		}
	case wmTimer:
		if s != nil && wParam == splashTimerID {
			s.onTimer(hwnd)
			return 0
		}
	case wmClose:
		_, _, _ = destroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		_, _, _ = killTimer.Call(hwnd, splashTimerID)
		if s != nil {
			s.cleanupGDI()
		}
		_, _, _ = postQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := defWindowProcW.Call(hwnd, message, wParam, lParam)
	return ret
}

// launchWithSplash displays an immediate native Win32 Forge-at-Night splash
// window, spawns cmd without blocking the Win32 message loop, and dismisses the
// splash once Electron's window appears (or the child exits / 90s cap elapses).
// Returns any error from cmd.Start().
func launchWithSplash(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Best-effort DPI awareness for sharp rendering on HiDPI Windows 11 displays.
	if setProcessDPIAware.Find() == nil {
		_, _, _ = setProcessDPIAware.Call()
	}

	initCallbacks()

	state := &splashState{
		dpi:       querySystemDPI(),
		startTime: time.Now(),
		subtitle:  splashSubtitleInit,
	}
	state.initGDI()

	hInst, _, _ := getModuleHandleW.Call(0)
	cursor, _, _ := loadCursorW.Call(0, idcArrow)
	className, err := syscall.UTF16PtrFromString("HirdforgeWorkbenchSplashClass")
	if err != nil {
		state.cleanupGDI()
		return startDetached(cmd)
	}
	windowTitle, err := syscall.UTF16PtrFromString(splashTitleText)
	if err != nil {
		state.cleanupGDI()
		return startDetached(cmd)
	}

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   wndProcCB,
		hInstance:     syscall.Handle(hInst),
		hCursor:       syscall.Handle(cursor),
		hbrBackground: 0, // WM_ERASEBKGND returns 1 and paint() fills with s.bgBrush; never assign a manually deleted brush here.
		lpszClassName: className,
	}
	atom, _, _ := registerClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	if atom == 0 {
		state.cleanupGDI()
		return startDetached(cmd)
	}

	width := scaleDPI(splashLogicalWidth, state.dpi)
	height := scaleDPI(splashLogicalHeight, state.dpi)
	wa := primaryWorkArea()
	x := wa.left + ((wa.right-wa.left)-width)/2
	y := wa.top + ((wa.bottom-wa.top)-height)/2

	activeSplash = state
	defer func() {
		activeSplash = nil
	}()

	hwnd, _, _ := createWindowExW.Call(
		wsExTopmost|wsExToolWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowTitle)),
		wsPopup|wsVisible,
		uintptr(x),
		uintptr(y),
		uintptr(width),
		uintptr(height),
		0,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		state.cleanupGDI()
		return startDetached(cmd)
	}
	state.hwnd = hwnd

	// Show and paint synchronously BEFORE spawning electron.exe so the user sees
	// the splash within ~100 ms even when Windows Defender scans electron.exe.
	_, _, _ = showWindow.Call(hwnd, swShowNormal)
	_, _, _ = updateWindow.Call(hwnd)
	timerID, _, _ := setTimer.Call(hwnd, splashTimerID, splashPollIntervalMs, 0)
	if timerID == 0 {
		_, _, _ = destroyWindow.Call(hwnd)
		state.cleanupGDI()
		return startDetached(cmd)
	}

	// Spawn and monitor electron.exe off the UI thread so the Win32 message pump
	// never stalls during Defender AV scanning of CreateProcessW.
	startedCh := make(chan struct{})
	go func() {
		startErr := cmd.Start()
		if startErr != nil {
			state.startErrMu.Lock()
			state.startErr = startErr
			state.startErrMu.Unlock()
			atomic.StoreInt32(&state.startFailed, 1)
			atomic.StoreInt32(&state.started, 1)
			close(startedCh)
			_, _, _ = postMessageW.Call(hwnd, wmClose, 0, 0)
			return
		}
		if cmd.Process != nil {
			atomic.StoreUint32(&state.electronPID, uint32(cmd.Process.Pid))
		}
		atomic.StoreInt32(&state.started, 1)
		close(startedCh)
		_ = cmd.Wait()
		atomic.StoreInt64(&state.exitedAtUnixN, time.Now().UnixNano())
	}()

	var m winMsg
	for {
		ret, _, _ := getMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = dispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	select {
	case <-startedCh:
		state.startErrMu.Lock()
		startErr := state.startErr
		state.startErrMu.Unlock()
		return startErr
	case <-time.After(2 * time.Second):
		return nil
	}
}

func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}
