//go:build windows
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"unicode/utf16"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/BurntSushi/toml"
	"github.com/getlantern/systray"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tarm/serial"
	lua "github.com/yuin/gopher-lua"
	webview "github.com/webview/webview_go"
	"golang.org/x/sys/windows/registry"
)

//go:embed static
var staticEmbed embed.FS
//go:embed index.html
var indexHTML string
//go:embed app.ico
var iconData []byte

// DefaultScrollback defines the default log buffer size.
// Updated to 1,000,000 for deep logging support.
const DefaultScrollback = 1000000

/**
 * @brief Theme configuration structure for UI customization.
 */
type Theme struct {
	Name string `toml:"name"`
	Background string `toml:"background"`
	Foreground string `toml:"foreground"`
	Cursor string `toml:"cursor"`
	Black string `toml:"black"`
	Red string `toml:"red"`
	Green string `toml:"green"`
	Yellow string `toml:"yellow"`
	Blue string `toml:"blue"`
	Magenta string `toml:"magenta"`
	Cyan string `toml:"cyan"`
	White string `toml:"white"`
	BrightBlack string `toml:"brightblack"`
	BrightRed string `toml:"brightred"`
	BrightGreen string `toml:"brightgreen"`
	BrightYellow string `toml:"brightyellow"`
	BrightBlue string `toml:"brightblue"`
	BrightMagenta string `toml:"brightmagenta"`
	BrightCyan string `toml:"brightcyan"`
	BrightWhite string `toml:"brightwhite"`
}

/**
 * @brief Main configuration structure.
 */
type Config struct {
	Serial struct {
		Port string `toml:"port"`
		Baud int `toml:"baud"`
		Databits int `toml:"databits"`
		Stopbits int `toml:"stopbits"`
		Parity string `toml:"parity"`
	} `toml:"serial"`
	Log struct {
		Path string `toml:"path"`
	} `toml:"log"`
	UI struct {
		Font string `toml:"font"`
		FontSize int `toml:"fontsize"`
		Timestamp bool `toml:"timestamp"`
		Shell bool `toml:"shell"`
		Scrollback int `toml:"scrollback"`
	} `toml:"ui"`
	Highlight struct {
		Groups []string `toml:"groups"`
	} `toml:"highlight"`
	Theme Theme `toml:"theme"`
	QuickCommands []QuickCommand `toml:"quick_commands"`
	APIKey string `toml:"api_key"` // agent REST API bearer token; generated on first run
	McpPort int `toml:"mcp_port"`  // FIXED port for the agent endpoints (/mcp + /api); 0 = default 8765, -1 = disabled
}

// QuickCommand is a user-defined one-click send button (persisted in config).
type QuickCommand struct {
	Name   string `toml:"name" json:"name"`
	Data   string `toml:"data" json:"data"`
	Suffix string `toml:"suffix" json:"suffix"` // "", "\n", "\r\n" (non-shell mode only)
}

/**
 * @brief App main struct holding application state.
 */
type App struct {
	config        Config
	port          *serial.Port
	isConnected   bool
	clients       map[string]*Client
	clientsMu     sync.RWMutex
	sendHistory   []string
	dataMode      string
	writeChan     chan []byte
	receiveChan   chan []byte
	mu            sync.Mutex
	ioDone        chan struct{}
	httpServer    *http.Server
	ctx           context.Context
	cancel        context.CancelFunc
	scriptEngine  *ScriptEngine
	instancePort  int
	isReconnecting bool
	instanceTitle string
	configFile    string
	logManager    *LogFileManager
	sessionLog    *SessionLog

	// ---- Agent REST API state ----
	apiMu   sync.Mutex // guards rxBuf/rxSeq/rxDropped
	rxBuf   []ApiEntry // ring buffer of RX/TX entries for agent polling
	rxSeq   int64      // last assigned sequence number
	rxDropped int      // entries evicted by ring-buffer wraparound
	lastRxAt time.Time // time of last device output (guarded by apiMu)

	// ---- script console log (mirrored for agent visibility) ----
	scriptLogMu    sync.Mutex
	scriptLogRing []string // last N script console lines
}

const scriptLogRingCapacity = 64

// ApiEntry is one record in the agent-visible serial activity log.
type ApiEntry struct {
	Seq       int64  `json:"seq"`
	Dir       string `json:"dir"` // "rx" (from device) or "tx" (sent to device)
	Ts        string `json:"ts"`
	Data      string `json:"data"`
}

// BatchItem is one command in a serialzero_send_batch sequence.
type BatchItem struct {
	Data            string `json:"data" jsonschema:"text/command to send"`
	Newline         string `json:"newline,omitempty" jsonschema:"line ending (default CRLF; see serialzero_send)"`
	Expect          string `json:"expect,omitempty" jsonschema:"optional substring to wait for in this command's response"`
	ExpectTimeoutMs int    `json:"expect_timeout_ms,omitempty" jsonschema:"expect timeout ms (default 5000, max 30000)"`
}

const apiRingCapacity = 4096

// ================= SESSION LOG (auto disk logging) =================

/**
 * @brief SessionLog writes the live serial session to a log file in
 *        ./logs (e.g. COM4_20260322_14-33-34.log). One file per connection.
 *        Writes go through a channel so the broadcast hot path never blocks.
 */
type SessionLog struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	writeCh  chan string
	flushCh  chan chan struct{}
	done     chan struct{}
}

// StartSessionLog creates the session log file and starts the writer goroutine.
func StartSessionLog(port, logDir string, timestamp bool) *SessionLog {
	// Anchor relative log dirs to the exe location: a relative "./logs"
	// resolves against the process CWD, which drifts depending on how the
	// app was launched (shortcut, double-click, different shell) — the
	// write side and the export side then look in different places.
	if !filepath.IsAbs(logDir) {
		if exePath, err := os.Executable(); err == nil {
			logDir = filepath.Join(filepath.Dir(exePath), logDir)
		}
	}
	os.MkdirAll(logDir, 0755)
	name := fmt.Sprintf("%s_%s.log", sanitizeLogName(port), time.Now().Format("20060102_15-04-05"))
	path := filepath.Join(logDir, name)
	file, err := os.Create(path)
	if err != nil {
		log.Printf("SessionLog: failed to create %s: %v", path, err)
		return nil
	}
	sl := &SessionLog{
		file:    file,
		path:    path,
		writeCh: make(chan string, 4096),
		flushCh: make(chan chan struct{}, 1),
		done:    make(chan struct{}),
	}
	go sl.writeLoop()
	log.Printf("SessionLog: started %s", path)
	return sl
}

// sanitizeLogName makes the port name safe for a filename.
func sanitizeLogName(port string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			return r
		}
		return '_'
	}, port)
}

func (sl *SessionLog) writeLoop() {
	buf := bufio.NewWriter(sl.file)
	for {
		select {
		case s, ok := <-sl.writeCh:
			if !ok {
				buf.Flush()
				sl.file.Close()
				close(sl.done)
				return
			}
			buf.WriteString(s)
			if buf.Buffered() >= 32*1024 {
				buf.Flush()
			}
		case ack := <-sl.flushCh:
			buf.Flush()
			close(ack)
		case <-time.After(500 * time.Millisecond):
			buf.Flush()
		}
	}
}

// Write queues a line for the session log; never blocks.
func (sl *SessionLog) Write(line string) {
	if sl == nil {
		return
	}
	select {
	case sl.writeCh <- line:
	default: // Drop on overflow rather than block the broadcast path
	}
}

// Close flushes and closes the session log (async-safe).
func (sl *SessionLog) Close() {
	if sl == nil {
		return
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.file == nil {
		return
	}
	close(sl.writeCh)
	<-sl.done
	sl.file = nil
}

// Path returns the current session log file path ("" if closed).
func (sl *SessionLog) Path() string {
	if sl == nil {
		return ""
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.file == nil {
		return ""
	}
	return sl.path
}

// Flush asks the writer goroutine to flush its buffer and waits for the ack.
func (sl *SessionLog) Flush() {
	if sl == nil {
		return
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.file == nil {
		return
	}
	ack := make(chan struct{})
	select {
	case sl.flushCh <- ack:
		<-ack
	case <-time.After(time.Second):
	}
}

/**
 * @brief Client wraps websocket connection.
 */
type Client struct {
	conn *websocket.Conn
	mu sync.Mutex
}

/**
 * @brief ScriptEngine manages Lua script execution and state.
 */
type ScriptEngine struct {
	app *App
	state *lua.LState
	ctx context.Context
	cancel context.CancelFunc
	serialDataChan chan string
	isRunning bool
	currentScript string
	mu sync.Mutex
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

var ansiRegex = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// logStripRegex strips ANSI CSI/OSC sequences and non-printable control
// characters (except \n, \r, \t) before writing to the session log file.
var logStripRegex = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\\x07\\x1b]*(\x07|\x1b\\\\)|[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")

// Win32 API declarations
var (
	modkernel32 = syscall.NewLazyDLL("kernel32.dll")
	procFreeConsole = modkernel32.NewProc("FreeConsole")
	procAllocConsole = modkernel32.NewProc("AllocConsole")
	moduser32 = syscall.NewLazyDLL("user32.dll")
	procFindWindowW = moduser32.NewProc("FindWindowW")
	procSendMessageW = moduser32.NewProc("SendMessageW")
	procLoadIconW = moduser32.NewProc("LoadIconW")
	procGetModuleHandleW = modkernel32.NewProc("GetModuleHandleW")
	procShowWindow = moduser32.NewProc("ShowWindow")
	procIsWindowVisible = moduser32.NewProc("IsWindowVisible")
	procMoveWindow = moduser32.NewProc("MoveWindow")
	procGetSystemMetrics = moduser32.NewProc("GetSystemMetrics")
	procEnumChildWindows = moduser32.NewProc("EnumChildWindows")
	procSetWindowLongPtrW = moduser32.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtrW = moduser32.NewProc("GetWindowLongPtrW")
	procSetWindowPos = moduser32.NewProc("SetWindowPos")
	procCallWindowProcW = moduser32.NewProc("CallWindowProcW")
	procGetClientRect = moduser32.NewProc("GetClientRect")
	procGetWindowRect = moduser32.NewProc("GetWindowRect")
	procGetWindow = moduser32.NewProc("GetWindow")
	procScreenToClient = moduser32.NewProc("ScreenToClient")
	procReleaseCapture = moduser32.NewProc("ReleaseCapture")
	procGetCursorPos = moduser32.NewProc("GetCursorPos")
	procPostMessageW = moduser32.NewProc("PostMessageW")
	procDefWindowProcW = moduser32.NewProc("DefWindowProcW")
	procIsZoomed = moduser32.NewProc("IsZoomed")
	procSystemParametersInfoW = moduser32.NewProc("SystemParametersInfoW")
	procMonitorFromWindow = moduser32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW   = moduser32.NewProc("GetMonitorInfoW")
	procRegisterClassExW              = moduser32.NewProc("RegisterClassExW")
	procCreateWindowExW               = moduser32.NewProc("CreateWindowExW")
	procLoadCursorW                   = moduser32.NewProc("LoadCursorW")
	procPostQuitMessage               = moduser32.NewProc("PostQuitMessage")
	procSetProcessDpiAwarenessContext = moduser32.NewProc("SetProcessDpiAwarenessContext")
	modole32                 = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx        = modole32.NewProc("CoInitializeEx")
	procCoUninitialize        = modole32.NewProc("CoUninitialize")
)

const (
	SW_HIDE = 0
	SW_SHOW = 5
	SW_MINIMIZE = 6
	SW_MAXIMIZE = 3
	SW_RESTORE = 9
	SM_CXSCREEN = 0
	SM_CYSCREEN = 1

	WS_POPUP = 0x80000000
	WS_CAPTION = 0x00C00000
	WS_SYSMENU = 0x00080000
	WS_THICKFRAME = 0x00040000
	WS_MINIMIZEBOX = 0x00020000
	WS_MAXIMIZEBOX = 0x00010000
	WS_VISIBLE = 0x10000000
	WS_OVERLAPPEDWINDOW = WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_THICKFRAME | WS_MINIMIZEBOX | WS_MAXIMIZEBOX
	WS_OVERLAPPED = 0x00000000

	SWP_FRAMECHANGED = 0x0020
	SWP_NOZORDER = 0x0004
	SWP_NOMOVE = 0x0002
	SWP_NOSIZE = 0x0001
	SWP_NOACTIVATE = 0x0010

	WM_DESTROY = 0x0002
	WM_SIZE = 0x0005
	WM_NCCALCSIZE = 0x0083
	WM_NCHITTEST = 0x0084
	WM_NCLBUTTONDOWN = 0x00A1
	WM_GETMINMAXINFO = 0x0024
	WM_SYSCOMMAND = 0x0112
	WM_CLOSE = 0x0010
	SC_MINIMIZE = 0xF020
	SC_MAXIMIZE = 0xF030
	SC_RESTORE = 0xF120

	SPI_GETWORKAREA = 0x0030

	WVR_VALIDRECTS = 0x400

	HTLEFT = 10
	HTRIGHT = 11
	HTTOP = 12
	HTTOPLEFT = 13
	HTTOPRIGHT = 14
	HTBOTTOM = 15
	HTBOTTOMLEFT = 16
	HTBOTTOMRIGHT = 17
	HTCAPTION = 2
	HTCLIENT = 1
	HTTRANSPARENT = 0xFFFFFFFF
	GW_CHILD = 5
	GW_HWNDNEXT = 2
	GWLP_WNDPROC = 0xFFFFFFFC
)

type RECT struct {
	Left, Top, Right, Bottom int32
}

// WNDCLASSEXW for registering our own top-level window class.
type WNDCLASSEXW struct {
	CbSize         uint32
	Style          uint32
	LpfnWndProc    uintptr
	CbClsExtra     int32
	CbWndExtra     int32
	HInstance      uintptr
	HIcon          uintptr
	HCursor        uintptr
	HbrBackground  uintptr
	LpszMenuName   *uint16
	LpszClassName  *uint16
	HIconSm        uintptr
}

// Keep the class-name buffer alive globally (pointer is stored in the OS).
var serialClassName, _ = syscall.UTF16PtrFromString("SerialZeroWnd")

type POINT struct {
	X, Y int32
}

type MINMAXINFO struct {
	ptReserved     POINT
	ptMaxSize      POINT
	ptMaxPosition  POINT
	ptMinTrackSize POINT
	ptMaxTrackSize POINT
}

// MONITORINFO: cbSize must be set before calling GetMonitorInfoW.
type MONITORINFO struct {
	CbSize    uint32
	RcMonitor RECT
	RcWork    RECT
	DwFlags   uint32
}

const MONITOR_DEFAULTTONEAREST = 2

var appHwnd uintptr = 0

// Manual-maximize state (SW_MAXIMIZE is not used; see toggleMaximizeWindow).
var wasMaximizedManual = false
var maximizedBeforeMaximize = RECT{}

// getWindowRect helper; returns zero RECT on failure.
func getWindowRect(hwnd uintptr) RECT {
	var r RECT
	ret, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ret == 0 {
		return RECT{}
	}
	return r
}
var wndProcCallback uintptr = 0

// Callbacks for hiding/showing child windows recursively
func showChildWindowProc(hwnd syscall.Handle, lparam uintptr) uintptr {
	procShowWindow.Call(uintptr(hwnd), SW_SHOW)
	return 1
}

var showChildCallback = syscall.NewCallback(showChildWindowProc)

// Moves the DIRECT child windows to fill the client area of hwnd.
// EnumChildWindows must NOT be used here: it enumerates ALL descendants
// recursively, and forcing Chromium's internal window hierarchy into one
// rectangle corrupts the WebView2 layout (that was the "tiny content after
// restore" bug). We walk only the first-level children via GW_CHILD.
func resizeChildWindows(hwnd uintptr) {
	var rect RECT
	r1, _, _ := procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	if r1 == 0 {
		return
	}
	child, _, _ := procGetWindow.Call(hwnd, uintptr(GW_CHILD))
	for child != 0 {
		procMoveWindow.Call(child, 0, 0, uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top), 1)
		child, _, _ = procGetWindow.Call(child, uintptr(GW_HWNDNEXT))
	}
}

// (Removed: WebView2 window-tree subclassing for HTCAPTION. Hit-test bubbling
// through the Chromium window tree does not work reliably; dragging is
// instead initiated explicitly - see the startWindowDrag bind.)

/**
 * @brief Creates the hidden frameless top-level window that WebView2 embeds into.
 *        Creating it ourselves (without WS_VISIBLE) means webview_go's internal
 *        ShowWindow(SW_SHOW) during webview_create is skipped entirely - that
 *        was the source of the white flash at startup.
 */
func createAppWindow(title string, width, height int) uintptr {
	wndProcCallback = syscall.NewCallback(windowProc)
	hInstance, _, _ := procGetModuleHandleW.Call(uintptr(0))
	arrow, _, _ := procLoadCursorW.Call(uintptr(0), uintptr(32512)) // IDC_ARROW
	wc := WNDCLASSEXW{}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	wc.LpfnWndProc = wndProcCallback
	wc.HInstance = hInstance
	wc.HCursor = arrow
	wc.LpszClassName = serialClassName
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	screenW, _, _ := procGetSystemMetrics.Call(uintptr(SM_CXSCREEN))
	screenH, _, _ := procGetSystemMetrics.Call(uintptr(SM_CYSCREEN))
	posX := (int(screenW) - width) / 2
	posY := (int(screenH) - height) / 2
	if posX < 0 {
		posX = 0
	}
	if posY < 0 {
		posY = 0
	}

	// No WS_CAPTION / WS_SYSMENU and no WS_VISIBLE: frameless from birth and
	// hidden until the frontend signals /ready. WS_THICKFRAME keeps the
	// resize borders (JS resize handles drive the actual resizing).
	style := uintptr(WS_THICKFRAME | WS_MINIMIZEBOX | WS_MAXIMIZEBOX)
	titlePtr, _ := syscall.UTF16PtrFromString(title)
	hwnd, _, _ := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(serialClassName)),
		uintptr(unsafe.Pointer(titlePtr)),
		style,
		uintptr(posX), uintptr(posY), uintptr(width), uintptr(height),
		0, 0, hInstance, 0)

	// Force a frame recalculation NOW: WM_NCCALCSIZE is only sent during a
	// frame-changing SetWindowPos. Without this the WS_THICKFRAME non-client
	// border keeps its default metrics and stays visible until some later
	// interaction triggers a re-layout.
	procSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0,
		uintptr(SWP_NOMOVE|SWP_NOSIZE|SWP_NOZORDER|SWP_FRAMECHANGED))

	return hwnd
}

/**
 * @brief Finds the window by title and sets its icon from the embedded resource.
 * @param title The title of the window to find.
 */
func setWindowIcon(title string) {
	time.Sleep(500 * time.Millisecond) // Wait for window to be created
	titlePtr, _ := syscall.UTF16PtrFromString(title)
	hwnd, _, _ := procFindWindowW.Call(uintptr(0), uintptr(unsafe.Pointer(titlePtr)))
	if hwnd == 0 {
		return
	}
	hInstance, _, _ := procGetModuleHandleW.Call(uintptr(0))
	icon, _, _ := procLoadIconW.Call(hInstance, uintptr(1))
	if icon == 0 {
		return
	}
	procSendMessageW.Call(hwnd, 0x0080, 1, icon) // Set Big Icon
	procSendMessageW.Call(hwnd, 0x0080, 0, icon) // Set Small Icon
}

func hideConsole() {
	procFreeConsole.Call()
}

func showConsole() {
	procAllocConsole.Call()
	outFile, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err == nil {
		os.Stdout = outFile
		os.Stderr = outFile
		log.SetOutput(outFile)
	}
	fmt.Println("Console opened. SerialZero is running.")
	fmt.Println("Web UI: http://localhost:8080")
}

func redirectStdoutToNull() {
	nullFile, err := os.OpenFile("NUL", os.O_WRONLY, 0)
	if err == nil {
		os.Stdout = nullFile
		os.Stderr = nullFile
		log.SetOutput(nullFile)
	}
}

/**
 * @brief Window procedure for our frameless window. WM_NCCALCSIZE->0
 *        extends the client area over the whole window; WM_NCHITTEST maps
 *        the top 32px to HTCAPTION so the OS handles dragging natively
 *        (WebView2 does not support -webkit-app-region: drag).
 */
func windowProc(hwnd syscall.Handle, msg uint32, wparam uintptr, lparam uintptr) uintptr {
	if msg == WM_NCCALCSIZE && wparam != 0 {
		return 0
	}
	if msg == WM_SIZE {
		// Keep the WebView2 child widget filling the client area.
		resizeChildWindows(uintptr(hwnd))
	}
	if msg == WM_DESTROY {
		// Our own window class: end the webview message loop on close.
		procPostQuitMessage.Call(0)
		return 0
	}
	if msg == WM_GETMINMAXINFO {
		// Use the work area of the monitor the window is on, not the primary
		// monitor's (SPI_GETWORKAREA): on multi-monitor setups maximizing on a
		// secondary monitor would otherwise size the window to the primary
		// monitor's work area — overflowing the statusbar off the screen.
		var rect RECT
		mon, _, _ := procMonitorFromWindow.Call(uintptr(hwnd), uintptr(MONITOR_DEFAULTTONEAREST))
		if mon != 0 {
			mi := MONITORINFO{CbSize: uint32(unsafe.Sizeof(MONITORINFO{}))}
			r1, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi)))
			if r1 != 0 {
				rect = mi.RcWork
			} else {
				procSystemParametersInfoW.Call(uintptr(SPI_GETWORKAREA), 0, uintptr(unsafe.Pointer(&rect)), 0)
			}
		} else {
			procSystemParametersInfoW.Call(uintptr(SPI_GETWORKAREA), 0, uintptr(unsafe.Pointer(&rect)), 0)
		}
		mmi := (*MINMAXINFO)(unsafe.Pointer(lparam))
		mmi.ptMaxPosition.X = rect.Left
		mmi.ptMaxPosition.Y = rect.Top
		mmi.ptMaxSize.X = rect.Right - rect.Left
		mmi.ptMaxSize.Y = rect.Bottom - rect.Top
		mmi.ptMinTrackSize.X = 200
		mmi.ptMinTrackSize.Y = 100
		return 0
	}
	if msg == WM_NCHITTEST {
		// Let the OS compute the default hit code first: with WS_THICKFRAME and
		// WM_NCCALCSIZE->0 the default proc still returns the resize-edge codes
		// (HTLEFT/HTRIGHT/...) for the window borders, and HTCLIENT inside.
		ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wparam, lparam)
		if ret == uintptr(HTCLIENT) {
			// Screen coords are packed in lparam (signed shorts).
			x := int16(uint16(lparam & 0xFFFF))
			y := int16(uint16((lparam >> 16) & 0xFFFF))
			pt := POINT{int32(x), int32(y)}
			procScreenToClient.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pt)))
			if pt.Y < 32 {
				// Top 32px of the client area acts as the caption bar: the OS
				// then owns dragging natively (DPI-correct across monitors).
				// WebView2 does NOT support -webkit-app-region: drag.
				return uintptr(HTCAPTION)
			}
		}
		return ret
	}
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wparam, lparam)
	return ret
}

func findAvailablePort(startPort int) (int, error) {
	for port := startPort; port < startPort+100; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			ln.Close()
			return port, nil
		}
	}
	return 0, fmt.Errorf("no available port in range %d-%d", startPort, startPort+99)
}

func main() {
	hideConsole()
	redirectStdoutToNull()

	exePath, _ := os.Executable()
	logDir := filepath.Dir(exePath)
	logFile, err := os.OpenFile(filepath.Join(logDir, "serialzero.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		log.SetOutput(io.MultiWriter(logFile, os.Stderr))
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	} else {
		log.SetOutput(os.Stderr)
	}
	log.Println("SerialZero starting...")

	instancePort, err := findAvailablePort(8080)
	if err != nil {
		log.Fatalf("Failed to find available port: %v", err)
	}
	baseConfigFile := filepath.Join(".", "config.toml")
	runtimeConfigFile := filepath.Join(".", fmt.Sprintf("config_%d.toml", instancePort))

	if _, err := os.Stat(baseConfigFile); err == nil {
		src, err := os.ReadFile(baseConfigFile)
		if err == nil {
			os.WriteFile(runtimeConfigFile, src, 0644)
		}
	}
	instanceTitle := fmt.Sprintf("SerialZero :%d", instancePort)

	ctx, cancel := context.WithCancel(context.Background())
	app := &App{
		clients:        make(map[string]*Client),
		sendHistory:    []string{},
		dataMode:       "ascii",
		writeChan:      make(chan []byte, 1024),
		receiveChan:    make(chan []byte, 32768),
		ctx:            ctx,
		cancel:         cancel,
		instancePort:   instancePort,
		instanceTitle:  instanceTitle,
		configFile:     runtimeConfigFile,
		logManager:     NewLogFileManager(),
	}
	defer os.Remove(runtimeConfigFile)

	app.loadConfig(baseConfigFile)
	go app.runWebServer()
	go app.runAgentServer()
	go func() {
		systray.Run(func() {
			systray.SetIcon(iconData)
			systray.SetTooltip(instanceTitle)
			mShowConsole := systray.AddMenuItem("Show Console", "Show the console window")
			systray.AddSeparator()
			mQuit := systray.AddMenuItem("Quit", "Exit the application")
			go func() {
				for {
					select {
					case <-mShowConsole.ClickedCh:
						showConsole()
					case <-mQuit.ClickedCh:
						systray.Quit()
						cancel()
						os.Exit(0)
					}
				}
			}()
		}, nil)
	}()
	time.Sleep(500 * time.Millisecond)

	// Per-monitor DPI awareness: all coordinates (JS screenX, MoveWindow,
	// GetWindowRect) become physical pixels - fixes the window offset when
	// dragging across monitors with different DPI.
	procSetProcessDpiAwarenessContext.Call(^uintptr(3)) // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2

	// Initialize COM (STA) on this thread BEFORE creating the webview: with an
	// external HWND, the webview library skips its own CoInitialize, and
	// CreateCoreWebView2Environment requires it.
	procCoInitializeEx.Call(0, uintptr(0x2)) // COINIT_APARTMENTTHREADED

	// Create the hidden frameless window BEFORE webview so it embeds into it
	// without ever showing it (no white flash).
	appHwnd = createAppWindow(instanceTitle, 1024, 768)
	w := webview.NewWindow(true, unsafe.Pointer(appHwnd))
	defer w.Destroy()

	w.Bind("minimizeWindow", func() {
		procShowWindow.Call(appHwnd, uintptr(SW_MINIMIZE))
	})
	w.Bind("maximizeWindow", func() {
		if wasMaximizedManual {
			return
		}
		// Same manual maximize as toggleMaximizeWindow (see comment there).
		mon, _, _ := procMonitorFromWindow.Call(appHwnd, uintptr(MONITOR_DEFAULTTONEAREST))
		if mon == 0 {
			procShowWindow.Call(appHwnd, uintptr(SW_MAXIMIZE))
			return
		}
		mi := MONITORINFO{CbSize: uint32(unsafe.Sizeof(MONITORINFO{}))}
		r1, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi)))
		if r1 == 0 {
			procShowWindow.Call(appHwnd, uintptr(SW_MAXIMIZE))
			return
		}
		maximizedBeforeMaximize = getWindowRect(appHwnd)
		wasMaximizedManual = true
		procSetWindowPos.Call(
			appHwnd, 0,
			uintptr(mi.RcWork.Left), uintptr(mi.RcWork.Top),
			uintptr(mi.RcWork.Right-mi.RcWork.Left), uintptr(mi.RcWork.Bottom-mi.RcWork.Top),
			uintptr(SWP_NOZORDER|SWP_NOACTIVATE))
		resizeChildWindows(appHwnd)
	})
	w.Bind("toggleMaximizeWindow", func() {
		if wasMaximizedManual {
			wasMaximizedManual = false
			if r := maximizedBeforeMaximize; r != (RECT{}) {
				procSetWindowPos.Call(
					appHwnd, 0,
					uintptr(r.Left), uintptr(r.Top),
					uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
					uintptr(SWP_NOZORDER|SWP_NOACTIVATE))
			} else {
				procShowWindow.Call(appHwnd, uintptr(SW_RESTORE))
			}
			resizeChildWindows(appHwnd)
			return
		}
		// Manual maximize instead of SW_MAXIMIZE: with WM_NCCALCSIZE->0 the OS
		// maximizes WS_THICKFRAME windows to the work area PLUS the resize
		// border, so our frameless client spills off-screen (statusbar cut on
		// the primary, whole window off-screen on secondary monitors). Place
		// the window exactly on the work area of its current monitor instead.
		mon, _, _ := procMonitorFromWindow.Call(appHwnd, uintptr(MONITOR_DEFAULTTONEAREST))
		if mon == 0 {
			procShowWindow.Call(appHwnd, uintptr(SW_MAXIMIZE))
			return
		}
		mi := MONITORINFO{CbSize: uint32(unsafe.Sizeof(MONITORINFO{}))}
		r1, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi)))
		if r1 == 0 {
			procShowWindow.Call(appHwnd, uintptr(SW_MAXIMIZE))
			return
		}
		// Remember the normal position so we can restore it later.
		maximizedBeforeMaximize = getWindowRect(appHwnd)
		wasMaximizedManual = true
		procSetWindowPos.Call(
			appHwnd, 0,
			uintptr(mi.RcWork.Left), uintptr(mi.RcWork.Top),
			uintptr(mi.RcWork.Right-mi.RcWork.Left), uintptr(mi.RcWork.Bottom-mi.RcWork.Top),
			uintptr(SWP_NOZORDER|SWP_NOACTIVATE))
		resizeChildWindows(appHwnd)
	})
	w.Bind("closeWindow", func() {
		procPostMessageW.Call(appHwnd, uintptr(WM_CLOSE), 0, 0)
	})
	// Native drag: called from JS on titlebar mousedown. Enters the OS's
	// modal move loop directly (same as clicking a real caption), bypassing
	// WebView2's hit-test entirely. DPI-correct across monitors.
	w.Bind("startWindowDrag", func() {
		// If manually maximized, un-maximize first so the window can be
		// dragged (a maximized window doesn't move). Restore to the normal
		// position, nudged so the title stays under the cursor.
		if wasMaximizedManual {
			wasMaximizedManual = false
			r := maximizedBeforeMaximize
			var pt POINT
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			if r != (RECT{}) {
				procSetWindowPos.Call(
					appHwnd, 0,
					uintptr(int32(pt.X)-64), uintptr(int32(pt.Y)-16),
					uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
					uintptr(SWP_NOZORDER|SWP_NOACTIVATE))
				resizeChildWindows(appHwnd)
			}
		}
		// Execute on the UI thread that owns the window: the modal move loop
		// entered by DefWindowProc(WM_NCLBUTTONDOWN) only behaves correctly on
		// the thread that created the window (Go bind callbacks otherwise run
		// on a webview worker thread).
		w.Dispatch(func() {
			log.Println("drag: dispatched on UI thread, hwnd =", appHwnd)
			procReleaseCapture.Call()
			var pt POINT
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			// lparam for WM_NCLBUTTONDOWN packs the cursor screen coords.
			lparam := uintptr(uint16(uint32(pt.X))) | (uintptr(uint16(uint32(pt.Y))) << 16)
			procSendMessageW.Call(appHwnd, uintptr(WM_NCLBUTTONDOWN), uintptr(HTCAPTION), lparam)
			log.Println("drag: WM_NCLBUTTONDOWN sent at", pt.X, pt.Y)
		})
	})
	w.Bind("resizeWindow", func(direction string, deltaX int, deltaY int) {
		var rect RECT
		procGetWindowRect.Call(appHwnd, uintptr(unsafe.Pointer(&rect)))
		switch direction {
		case "n":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left), uintptr(rect.Top+int32(deltaY)), uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top-int32(deltaY)), 1)
		case "s":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left), uintptr(rect.Top), uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top+int32(deltaY)), 1)
		case "w":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left+int32(deltaX)), uintptr(rect.Top), uintptr(rect.Right-rect.Left-int32(deltaX)), uintptr(rect.Bottom-rect.Top), 1)
		case "e":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left), uintptr(rect.Top), uintptr(rect.Right-rect.Left+int32(deltaX)), uintptr(rect.Bottom-rect.Top), 1)
		case "nw":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left+int32(deltaX)), uintptr(rect.Top+int32(deltaY)), uintptr(rect.Right-rect.Left-int32(deltaX)), uintptr(rect.Bottom-rect.Top-int32(deltaY)), 1)
		case "ne":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left), uintptr(rect.Top+int32(deltaY)), uintptr(rect.Right-rect.Left+int32(deltaX)), uintptr(rect.Bottom-rect.Top-int32(deltaY)), 1)
		case "sw":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left+int32(deltaX)), uintptr(rect.Top), uintptr(rect.Right-rect.Left-int32(deltaX)), uintptr(rect.Bottom-rect.Top+int32(deltaY)), 1)
		case "se":
			procMoveWindow.Call(appHwnd, uintptr(rect.Left), uintptr(rect.Top), uintptr(rect.Right-rect.Left+int32(deltaX)), uintptr(rect.Bottom-rect.Top+int32(deltaY)), 1)
		}
	})

	// 2. Configure window
	w.SetTitle(instanceTitle)
	// The WebView2 widget is created 0x0; stretch it to our client area once.
	resizeChildWindows(appHwnd)

	// 4. Fallback: force show after 5 seconds if frontend fails to signal
	go func() {
		time.Sleep(5 * time.Second)
		if appHwnd != 0 {
			visible, _, _ := procIsWindowVisible.Call(appHwnd)
			if visible == 0 {
				procShowWindow.Call(appHwnd, SW_SHOW)
				procEnumChildWindows.Call(appHwnd, showChildCallback, 0)
			}
		}
	}()

	// 5. Navigate and run
	w.Navigate(fmt.Sprintf("http://localhost:%d", instancePort))
	go setWindowIcon(instanceTitle)
	w.Run()
	cancel()
	os.Exit(0)
}

// runAgentServer serves ONLY the agent endpoints (/mcp + /api) on a FIXED
// port (default 8765), decoupled from the UI port. The UI port drifts across
// instances (findAvailablePort), which made agent registrations go stale;
// the agent port is stable so `claude mcp add` survives restarts. The first
// instance to start owns it; later instances log a hint and skip (their
// per-instance /mcp + /api on the UI port still work).
func (a *App) runAgentServer() {
	a.mu.Lock()
	mcpPort := a.config.McpPort
	a.mu.Unlock()
	if mcpPort == -1 {
		return
	}
	if mcpPort == 0 {
		mcpPort = 8765
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", mcpPort))
	if err != nil {
		log.Printf("AgentServer: fixed port %d unavailable (%v) — another SerialZero owns it; agents should use the running instance", mcpPort, err)
		return
	}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	api := r.Group("/api")
	api.Use(func(c *gin.Context) {
		if !a.apiAuth(c) {
			c.Header("WWW-Authenticate", "Bearer")
			c.JSON(401, gin.H{"error": "invalid or missing API key (Authorization: Bearer <key> from config.toml)"})
			c.Abort()
			return
		}
		c.Next()
	})
	api.GET("/status", a.handleApiStatus)
	api.GET("/data", a.handleApiData)
	api.POST("/send", a.handleApiSend)
	api.GET("/scan", a.handleApiScan)
	api.POST("/clear", a.handleApiClear)
	mcpHandler := a.mcpHTTPHandler()
	r.Any("/mcp", func(c *gin.Context) {
		if !a.apiAuth(c) {
			c.Header("WWW-Authenticate", "Bearer")
			c.JSON(401, gin.H{"error": "invalid or missing API key (Authorization: Bearer <key> from config.toml)"})
			return
		}
		mcpHandler.ServeHTTP(c.Writer, c.Request)
	})
	srv := &http.Server{Handler: r}
	log.Printf("AgentServer: /mcp and /api on http://127.0.0.1:%d (fixed port; stable across restarts)", mcpPort)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Printf("AgentServer stopped: %v", err)
	}
}

func (a *App) runWebServer() {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	// Route gin's own output (incl. panic stack traces from Recovery) to the
	// same log file — stderr is invisible under -H windowsgui.
	if exePath, _ := os.Executable(); exePath != "" {
		if f, err := os.OpenFile(filepath.Join(filepath.Dir(exePath), "serialzero.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
			gin.DefaultErrorWriter = f
			gin.DefaultWriter = f
		}
	}
	staticFS, err := fs.Sub(staticEmbed, "static")
	if err != nil {
		log.Printf("Failed to get static sub-fs: %v", err)
		return
	}
	r.StaticFS("/static", http.FS(staticFS))
	// Prevent WebView2/browser from serving stale embedded assets (no mtime → heuristic caching)
	r.Use(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/static/") || c.Request.URL.Path == "/" {
			c.Header("Cache-Control", "no-store")
		}
		c.Next()
	})
	r.GET("/", func(c *gin.Context) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(indexHTML))
	})

	// Endpoint to receive frontend ready signal and show main window smoothly
	r.POST("/ready", func(c *gin.Context) {
		go func() {
			if appHwnd != 0 {
				procShowWindow.Call(appHwnd, SW_SHOW)
				procEnumChildWindows.Call(appHwnd, showChildCallback, 0)
			}
		}()
		c.JSON(200, gin.H{"status": "ok"})
	})

	r.GET("/ws", a.handleWebSocket)

	// ---- Agent REST API (bearer-token guarded) ----
	api := r.Group("/api")
	api.Use(func(c *gin.Context) {
		if !a.apiAuth(c) {
			c.Header("WWW-Authenticate", "Bearer")
			c.JSON(401, gin.H{"error": "invalid or missing API key (Authorization: Bearer <key> from config.toml)"})
			c.Abort()
			return
		}
		c.Next()
	})
	api.GET("/status", a.handleApiStatus)
	api.GET("/data", a.handleApiData)
	api.POST("/send", a.handleApiSend)
	api.GET("/scan", a.handleApiScan)
	api.POST("/clear", a.handleApiClear)

	// ---- MCP endpoint (same bearer-token guard) ----
	mcpHandler := a.mcpHTTPHandler()
	r.Any("/mcp", func(c *gin.Context) {
		if !a.apiAuth(c) {
			c.Header("WWW-Authenticate", "Bearer")
			c.JSON(401, gin.H{"error": "invalid or missing API key (Authorization: Bearer <key> from config.toml)"})
			return
		}
		mcpHandler.ServeHTTP(c.Writer, c.Request)
	})

	r.POST("/connect", a.handleConnect)
	r.POST("/disconnect", a.handleDisconnect)
	r.POST("/scan", a.handleScan)
	r.POST("/listfonts", a.handleListFonts)
	r.POST("/setbaud", a.handleSetBaud)
	r.POST("/send", a.handleSend)
	r.POST("/setport", a.handleSetPort)
	r.POST("/setmode", a.handleSetMode)
	r.POST("/clear", a.handleClear)
	r.POST("/getconfig", a.handleGetConfig)
	r.POST("/saveconfig", a.handleSaveConfig)
	r.POST("/listscripts", a.handleListScripts)
	r.POST("/runscript", a.handleRunScript)
	r.POST("/stopscript", a.handleStopScript)
	r.POST("/exportlog", a.handleExportLog)
	r.POST("/exportsession", a.handleExportSession)
	r.POST("/uploadlog", a.handleUploadLog)
	r.POST("/browsefile", a.handleBrowseFile)
	r.POST("/browsesavefile", a.handleBrowseSaveFile)
	r.POST("/openlog", a.handleOpenLog)
	r.POST("/readlog", a.handleReadLog)
	r.POST("/searchlog", a.handleSearchLog)
	r.POST("/closelog", a.handleCloseLog)
	r.POST("/rotateapikey", a.handleRotateApiKey)

	a.httpServer = &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", a.instancePort), Handler: r}
	go func() {
		if err := a.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP server error: %v", err)
		}
	}()
	<-a.ctx.Done()
}

func (a *App) handleWebSocket(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	clientID := uuid.New().String()
	a.clientsMu.Lock()
	a.clients[clientID] = &Client{conn: conn}
	a.clientsMu.Unlock()
	defer func() {
		a.clientsMu.Lock()
		delete(a.clients, clientID)
		a.clientsMu.Unlock()
		conn.Close()
	}()

	a.sendToClient(clientID, map[string]interface{}{
		"type": "config",
		"config": a.config,
		"connected": a.isConnected,
		"mode": a.dataMode,
	})

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var data map[string]interface{}
		if err := json.Unmarshal(message, &data); err == nil {
			if data["type"] == "input" {
				if inputData, ok := data["data"].(string); ok {
					if a.isConnected {
						select {
						case a.writeChan <- []byte(inputData):
						default:
						}
					}
				}
			}
		}
	}
}

func (a *App) broadcast(message interface{}) {
	data, _ := json.Marshal(message)
	a.clientsMu.RLock()
	clientsCopy := make(map[string]*Client, len(a.clients))
	for id, c := range a.clients {
		clientsCopy[id] = c
	}
	a.clientsMu.RUnlock()

	for id, client := range clientsCopy {
		if client == nil {
			continue
		}
		client.mu.Lock()
		client.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		err := client.conn.WriteMessage(websocket.TextMessage, data)
		client.mu.Unlock()
		if err != nil {
			a.clientsMu.Lock()
			if cur, ok := a.clients[id]; ok && cur == client {
				delete(a.clients, id)
			}
			a.clientsMu.Unlock()
			client.conn.Close()
		}
	}
}

func (a *App) sendToClient(clientID string, message interface{}) {
	data, _ := json.Marshal(message)
	a.clientsMu.RLock()
	client, ok := a.clients[clientID]
	a.clientsMu.RUnlock()
	if !ok || client == nil {
		return
	}
	client.mu.Lock()
	client.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	err := client.conn.WriteMessage(websocket.TextMessage, data)
	client.mu.Unlock()
	if err != nil {
		a.clientsMu.Lock()
		if cur, ok := a.clients[clientID]; ok && cur == client {
			delete(a.clients, clientID)
		}
		a.clientsMu.Unlock()
		client.conn.Close()
	}
}

func (a *App) handleConnect(c *gin.Context) {
	if a.isConnected {
		c.JSON(200, gin.H{"status": "already connected"})
		return
	}
	if a.isReconnecting {
		a.stopReconnectWatch() // manual connect takes priority over the watcher
	}
	if err := a.connectCore(); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}
	a.broadcast(map[string]interface{}{"type": "status", "message": fmt.Sprintf("Serial port %s connected", a.config.Serial.Port)})
	c.JSON(200, gin.H{"status": "connected"})
}

// connectCore opens the serial port using the current a.config.Serial
// settings and starts the IO goroutines. Callers broadcast the UI status.
func (a *App) connectCore() error {
	cfg := &serial.Config{
		Name: a.config.Serial.Port,
		Baud: a.config.Serial.Baud,
		Size: byte(a.config.Serial.Databits),
		StopBits: serial.StopBits(a.config.Serial.Stopbits),
		Parity: serial.Parity(a.config.Serial.Parity[0]),
		ReadTimeout: time.Millisecond * 100,
	}
	port, err := serial.OpenPort(cfg)
	if err != nil {
		return err
	}
	a.port = port
	a.isConnected = true
	a.writeChan = make(chan []byte, 1024)
	a.receiveChan = make(chan []byte, 32768)
	a.sessionLog = StartSessionLog(a.config.Serial.Port, a.config.Log.Path, a.config.UI.Timestamp)
	a.ioDone = make(chan struct{})
	go a.readData()
	go a.processReceiver()
	go a.writeLoop()
	return nil
}

func (a *App) handleDisconnect(c *gin.Context) {
	if !a.isConnected {
		if a.isReconnecting {
			a.stopReconnectWatch() // user explicitly gives up on the dead port
			c.JSON(200, gin.H{"status": "disconnected"})
		} else {
			c.JSON(200, gin.H{"status": "not connected"})
		}
		return
	}
	if a.sessionLog != nil {
		a.sessionLog.Close()
		a.sessionLog = nil
	}
	if a.port != nil {
		a.port.Close()
		a.port = nil
	}
	a.isConnected = false
	if a.ioDone != nil {
		close(a.ioDone) // signal reader/processor/writer goroutines to exit
		a.ioDone = nil
	}
	// Do NOT close writeChan/receiveChan: goroutines may still be blocked on
	// them; they exit via ioDone instead. New channels are created on connect.
	a.broadcast(map[string]interface{}{"type": "status", "message": "Serial port disconnected"})
	c.JSON(200, gin.H{"status": "disconnected"})
}

// stopReconnectWatch cancels an in-flight reconnect watcher (manual connect
// or disconnect during the wait).
func (a *App) stopReconnectWatch() {
	a.mu.Lock()
	a.isReconnecting = false
	port := a.port
	a.port = nil
	a.mu.Unlock()
	if port != nil {
		port.Close()
	}
}

// watchForReconnect: the read loop detected the port is gone (unplugged).
// Poll for the device to reappear and transparently resume the session —
// channels and session log carry over, so the frontend never sees a break.
// Gives up after 5 minutes and hands control back to the user.
func (a *App) watchForReconnect() {
	a.mu.Lock()
	if !a.isConnected || a.isReconnecting {
		a.mu.Unlock()
		return // manual disconnect beat us to it, or a watcher already runs
	}
	a.isReconnecting = true
	deadPort := a.port
	a.mu.Unlock()

	// Close the dead handle (harmless if already invalidated) so OpenPort
	// below is the sole owner of the device when it reappears.
	if deadPort != nil {
		deadPort.Close()
	}
	a.isConnected = false
	a.broadcast(map[string]interface{}{
		"type":    "reconnect_wait",
		"message": fmt.Sprintf("Port %s removed — waiting for reinsertion", a.config.Serial.Port),
	})

	cfg := &serial.Config{
		Name:        a.config.Serial.Port,
		Baud:        a.config.Serial.Baud,
		Size:        byte(a.config.Serial.Databits),
		StopBits:    serial.StopBits(a.config.Serial.Stopbits),
		Parity:      serial.Parity(a.config.Serial.Parity[0]),
		ReadTimeout: time.Millisecond * 100,
	}
	const maxWait = 300 // seconds
	for i := 0; i < maxWait; i++ {
		time.Sleep(time.Second)
		a.mu.Lock()
		if !a.isReconnecting { // user disconnected or connected manually
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		port, err := serial.OpenPort(cfg)
		if err != nil {
			continue // still unplugged
		}
		// Device is back: resume the session with the existing channels,
		// log file, and frontend state.
		a.mu.Lock()
		if !a.isReconnecting { // manual action raced us to the lock
			a.mu.Unlock()
			port.Close()
			return
		}
		a.isReconnecting = false
		a.port = port
		a.isConnected = true
		// Retire the old ioDone: the pre-unplug processReceiver/writeLoop are
		// still parked on the channels (nothing closed ioDone while we waited).
		// Signal them out, then issue a fresh one so the new goroutine set has
		// a live stop signal. Two consumers on receiveChan would interleave
		// mid-line and garble the terminal — exactly what a plain reconnect
		// bug looks like.
		if a.ioDone != nil {
			close(a.ioDone)
		}
		a.ioDone = make(chan struct{})
		a.mu.Unlock()
		go a.readData()
		go a.processReceiver()
		go a.writeLoop()
		a.broadcast(map[string]interface{}{
			"type":    "reconnected",
			"message": fmt.Sprintf("Port %s reconnected", a.config.Serial.Port),
		})
		return
	}
	// Timed out waiting.
	a.mu.Lock()
	a.isReconnecting = false
	a.mu.Unlock()
	a.broadcast(map[string]interface{}{
		"type":    "reconnect_failed",
		"message": fmt.Sprintf("Port %s did not reappear within 5 min — click Connect to retry", a.config.Serial.Port),
	})
}

func (a *App) handleScan(c *gin.Context) {
	var ports []string
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		names, _ := k.ReadValueNames(0)
		for _, name := range names {
			val, _, err := k.GetStringValue(name)
			if err == nil {
				ports = append(ports, val)
			}
		}
		sort.Strings(ports)
		}
		c.JSON(200, gin.H{"status": "ok", "ports": ports})
}

// ================= AGENT REST API =================
//
// A minimal polling API so external agents (Claude Code, scripts, CI) can
// drive the serial session without the web UI:
//
//   GET  /api/status          connection state + current sequence watermark
//   GET  /api/data?since=N    incremental entries with seq > N
//   POST /api/send            {data, suffix?} → writeChan
//   GET  /api/scan            available ports
//
// All /api routes require "Authorization: Bearer <api_key>" from config.toml.

// apiAppend records one RX/TX entry into the ring buffer. O(1); the lock is
// held only for the append, never across serial reads.
func (a *App) apiAppend(dir string, data []byte) {
	a.apiMu.Lock()
	a.rxSeq++
	if dir == "rx" {
		a.lastRxAt = time.Now()
	}
	e := ApiEntry{Seq: a.rxSeq, Dir: dir, Ts: time.Now().Format("15:04:05.000"), Data: string(data)}
	if len(a.rxBuf) >= apiRingCapacity {
		// Full ring: seq s lives at slice index (s-1)%cap (matches the
		// fill phase where seq s is appended at index s-1). Overwriting the
		// oldest entry evicts seq rxSeq-cap+1.
		a.rxBuf[int((a.rxSeq-1)%apiRingCapacity)] = e
		a.rxDropped++
	} else {
		a.rxBuf = append(a.rxBuf, e)
	}
	a.apiMu.Unlock()
}

// apiEntries returns up to limit entries with seq > since. truncated=true
// means the caller's since watermark fell off the ring — the caller must
// reset its local view rather than concatenate.
func (a *App) apiEntries(since int64, limit int) (entries []ApiEntry, next int64, truncated bool) {
	a.apiMu.Lock()
	defer a.apiMu.Unlock()
	n := len(a.rxBuf)
	if n == 0 {
		return nil, a.rxSeq, false
	}
	oldest := a.rxBuf[0].Seq
	if since > 0 && since < oldest-1 {
		truncated = true
		since = oldest - 1 // deliver everything we still have
	}
	next = since
	// Ring stores seq s at slice index (s-1)%cap. When full, the oldest
	// entry has seq rxSeq-n+1 → index (rxSeq-n)%cap.
	var start int
	if n == apiRingCapacity {
		start = int((a.rxSeq - int64(n)) % apiRingCapacity)
	}
	for k := 0; k < n; k++ {
		i := (start + k) % n
		if a.rxBuf[i].Seq > since {
			if len(entries) >= limit {
				break
			}
			entries = append(entries, a.rxBuf[i])
			next = a.rxBuf[i].Seq
		}
	}
	return entries, next + 1, truncated
}

// apiClear drops all buffered entries and resets the sequence counter, so a
// fresh reader can start from since=0 again.
func (a *App) apiClear() int64 {
	a.apiMu.Lock()
	a.rxBuf = a.rxBuf[:0]
	a.rxSeq = 0
	a.rxDropped = 0
	a.apiMu.Unlock()
	return 0
}

// scriptLogBroadcast mirrors a script console line into a bounded ring (for
// agent visibility via the MCP script tool) and forwards it to the UI.
func (a *App) scriptLogBroadcast(msg string) {
	a.scriptLogMu.Lock()
	a.scriptLogRing = append(a.scriptLogRing, msg)
	if len(a.scriptLogRing) > scriptLogRingCapacity {
		a.scriptLogRing = a.scriptLogRing[len(a.scriptLogRing)-scriptLogRingCapacity:]
	}
	a.scriptLogMu.Unlock()
	a.broadcast(map[string]interface{}{"type": "script_log", "message": msg})
}

// waitScan blocks until an rx entry containing pattern arrives after the
// given seq watermark, or the timeout expires. It polls the agent ring
// buffer (cheap: apiMu only, never a.mu) so it cannot deadlock against the
// serial IO goroutines. Returns matched lines (ANSI-stripped), the new
// watermark (advanced past everything scanned), and whether it timed out.
// On a match it keeps draining briefly (up to 150ms) so multi-line responses
// arrive in one result.
// mcpSendOne sends one payload (with the serialzero_send semantics) and,
// if expect != "", waits for it. Shared by serialzero_send and send_batch.
// notify broadcasts an "agent is sending" toast to the UI so the human
// sees agent activity (batch calls notify once for the whole batch instead).
func (a *App) mcpSendOne(ctx context.Context, data, newline, expect string, expectTimeoutMs int, notify bool) (map[string]any, bool) {
	a.mu.Lock()
	connected := a.isConnected && a.port != nil
	a.mu.Unlock()
	if !connected {
		return map[string]any{"ok": false, "error": "serial port not connected"}, false
	}
	payload := data
	switch newline {
	case "\r", "\n", "\r\n":
		if !strings.HasSuffix(payload, newline) {
			payload += newline
		}
	case "none":
	default: // default and "": CRLF
		if !strings.HasSuffix(payload, "\r\n") && !strings.HasSuffix(payload, "\r") && !strings.HasSuffix(payload, "\n") {
			payload += "\r\n"
		}
	}
	if payload == "" {
		return map[string]any{"ok": false, "error": "empty payload"}, false
	}
	// Wait watermark: captured BEFORE the tx entry is appended, so only
	// device output that arrives after the send is matched.
	a.apiMu.Lock()
	since := a.rxSeq
	a.apiMu.Unlock()
	select {
	case a.writeChan <- []byte(payload):
	default:
		return map[string]any{"ok": false, "error": "write queue full"}, false
	}
	a.apiAppend("tx", []byte(payload))
	// Mirror the tx into the session log with an agent marker so grep
	// history shows who sent what ('>>>' = human/UI sends, '>>agent>' = MCP).
	if a.sessionLog != nil {
		a.sessionLog.Write(">>agent> " + logStripRegex.ReplaceAllString(strings.TrimRight(payload, "\r\n"), "") + "\n")
	}
	if notify {
		preview := strings.TrimRight(payload, "\r\n")
		if i := strings.IndexByte(preview, '\n'); i >= 0 {
			preview = preview[:i]
		}
		if len(preview) > 60 {
			preview = preview[:57] + "..."
		}
		a.broadcast(map[string]interface{}{"type": "status", "message": "🤖 agent send: " + preview})
	}
	result := map[string]any{"ok": true, "sent": payload}
	if expect != "" {
		if expectTimeoutMs <= 0 || expectTimeoutMs > 30000 {
			expectTimeoutMs = 5000
		}
		matches, next, timedOut := a.waitScan(ctx, since, expect, time.Duration(expectTimeoutMs)*time.Millisecond)
		result["matched"] = matches
		result["next"] = next
		result["timed_out"] = timedOut
	}
	return result, true
}

func (a *App) waitScan(ctx context.Context, since int64, pattern string, timeout time.Duration) ([]string, int64, bool) {
	deadline := time.Now().Add(timeout)
	next := since
	// acc accumulates rx text since the watermark. Serial data arrives in
	// arbitrary chunks: a target line may straddle two entries (or a partial
	// line is flushed without a newline), so per-entry matching misses it.
	// Matching against the joined text is chunk-boundary-proof.
	acc := ""
	matched := false
	lastDataAt := time.Time{} // time new data was last appended
	for {
		entries, _, _ := a.apiEntries(next, 64)
		for _, e := range entries {
			next = e.Seq + 1
			if e.Dir != "rx" {
				continue
			}
			acc += logStripRegex.ReplaceAllString(e.Data, "")
			lastDataAt = time.Now()
		}
		// cap the accumulator so a chatty device cannot grow it unbounded;
		// keep the last 32KB (a matched line is well under that).
		if len(acc) > 32*1024 {
			acc = acc[len(acc)-32*1024:]
		}
		if strings.Contains(acc, pattern) {
			matched = true
		}
		now := time.Now()
		if matched {
			// Drain the tail of the response: keep collecting until new data
			// stops arriving for 150ms (multi-line responses return in one
			// result), but never later than deadline + 150ms.
			if now.After(lastDataAt.Add(150 * time.Millisecond)) || now.After(deadline.Add(150 * time.Millisecond)) {
				return extractLinesWith(acc, pattern), next, false
			}
		} else if now.After(deadline) {
			return nil, next, true
		}
		select {
		case <-ctx.Done():
			return nil, next, false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// extractLinesWith returns the individual lines of text containing pattern
// (bounded), so the caller sees whole lines rather than raw chunks.
func extractLinesWith(text, pattern string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.Contains(line, pattern) {
			out = append(out, line)
			if len(out) >= 20 {
				break
			}
		}
	}
	return out
}

// grepSessionLog scans the last N lines of the session log file for a
// substring, returning matching lines (with context) and the number of
// lines scanned. Line numbers in the result are 1-based within the scanned
// tail. Read-only; the log writer keeps flushing to disk.
func grepSessionLog(path, pattern string, lastN, ctxLines, fromLine int) ([]map[string]any, int) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	st, _ := f.Stat()
	size := st.Size()
	// Session logs are at most a few MB — read the whole file (bounded by
	// a 64MB sanity cap) and take the tail; the chunked backwards walk is
	// not worth the complexity at these sizes.
	if size > 64*1024*1024 {
		return nil, 0
	}
	buf, err := io.ReadAll(f)
	if err != nil {
		return nil, 0
	}
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if len(lines) > lastN {
		lines = lines[len(lines)-lastN:]
	}
	if fromLine > 0 {
		if fromLine >= len(lines) {
			return nil, len(lines) // nothing new since that line
		}
		lines = lines[fromLine:]
	}
	var out []map[string]any
	for i, l := range lines {
		if strings.Contains(l, pattern) {
			entry := map[string]any{"line": i + 1, "text": l}
			if ctxLines > 0 {
				lo := i - ctxLines
			if lo < 0 {
				lo = 0
			}
			hi := i + ctxLines
			if hi >= len(lines) {
				hi = len(lines) - 1
			}
			var ctx []string
			for j := lo; j <= hi; j++ {
				if j != i {
					ctx = append(ctx, lines[j])
				}
			}
			entry["context"] = ctx
			}
			out = append(out, entry)
		}
	}
	return out, len(lines)
}

func (a *App) apiAuth(c *gin.Context) bool {
	h := c.GetHeader("Authorization")
	return h == "Bearer "+a.config.APIKey && a.config.APIKey != ""
}
func (a *App) handleApiStatus(c *gin.Context) {
	a.mu.Lock()
	connected, port, baud := a.isConnected, a.config.Serial.Port, a.config.Serial.Baud
	a.mu.Unlock()
	a.apiMu.Lock()
	seq, dropped, cap, n := a.rxSeq, a.rxDropped, apiRingCapacity, len(a.rxBuf)
	a.apiMu.Unlock()
	var logFile string
	if a.sessionLog != nil {
		logFile = a.sessionLog.path
	}
	c.JSON(200, gin.H{
		"connected": connected, "reconnecting": a.isReconnecting,
		"port": port, "baud": baud,
		"rx_seq": seq, "rx_dropped": dropped,
		"ring_capacity": cap, "ring_size": n,
		"log_file": logFile,
	})
}

func (a *App) handleApiData(c *gin.Context) {
	since, _ := strconv.ParseInt(c.Query("since"), 10, 64)
	limit := 500
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 && v <= 5000 {
		limit = v
	}
	entries, next, truncated := a.apiEntries(since, limit)
	if entries == nil {
		entries = []ApiEntry{}
	}
	c.JSON(200, gin.H{
		"entries": entries, "next": next, "truncated": truncated,
		"connected": a.isConnected,
	})
}

func (a *App) handleApiSend(c *gin.Context) {
	var req struct {
		Data   string `json:"data"`
		Suffix string `json:"suffix"` // "", "\n", "\r\n"
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"ok": false, "error": "invalid JSON body"})
		return
	}
	a.mu.Lock()
	connected := a.isConnected && a.port != nil
	a.mu.Unlock()
	if !connected {
		c.JSON(200, gin.H{"ok": false, "error": "serial port not connected"})
		return
	}
	// Accept both literal "\n"/"\r\n" strings and real control characters.
	suffix := strings.NewReplacer(`\n`, "\n", `\r`, "\r").Replace(req.Suffix)
	payload := []byte(req.Data + suffix)
	if len(payload) == 0 {
		c.JSON(200, gin.H{"ok": false, "error": "empty payload"})
		return
	}
	select {
	case a.writeChan <- payload:
	default:
		c.JSON(200, gin.H{"ok": false, "error": "write queue full"})
		return
	}
	a.apiAppend("tx", payload)
	c.JSON(200, gin.H{"ok": true})
}

// handleApiClear resets the agent ring buffer. After this, GET /api/data
// (since=0) returns only what arrived after the clear — the natural
// "start fresh" primitive for agents.
func (a *App) handleApiClear(c *gin.Context) {
	a.apiClear()
	c.JSON(200, gin.H{"ok": true, "rx_seq": 0})
}

// handleRotateApiKey generates a fresh agent API key. Writes both the live
// config and the base config.toml so the new key survives restarts (the
// runtime instance file is temporary in multi-instance mode).
func (a *App) handleRotateApiKey(c *gin.Context) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		c.JSON(200, gin.H{"error": err.Error()})
		return
	}
	newKey := hex.EncodeToString(b)
	a.config.APIKey = newKey

	baseConfigFile := filepath.Join(".", "config.toml")
	var baseCfg Config
	if _, err := toml.DecodeFile(baseConfigFile, &baseCfg); err != nil {
		baseCfg = a.config
	}
	baseCfg.APIKey = newKey
	if f, err := os.Create(baseConfigFile); err == nil {
		toml.NewEncoder(f).Encode(baseCfg)
		f.Close()
	} else {
		c.JSON(200, gin.H{"error": "cannot write config.toml"})
		return
	}
	c.JSON(200, gin.H{"api_key": newKey})
}

func (a *App) handleApiScan(c *gin.Context) {	var ports []string
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		names, _ := k.ReadValueNames(0)
		for _, name := range names {
			val, _, err := k.GetStringValue(name)
			if err == nil {
				ports = append(ports, val)
			}
		}
		sort.Strings(ports)
	}
	c.JSON(200, gin.H{"ports": ports})
}

// ================= SYSTEM FONT ENUMERATION =================

var (
	modgdi32                  = syscall.NewLazyDLL("gdi32.dll")
	procEnumFontFamiliesExW   = modgdi32.NewProc("EnumFontFamiliesExW")
	procCreateCompatibleDC    = modgdi32.NewProc("CreateCompatibleDC")
	procDeleteDC              = modgdi32.NewProc("DeleteDC")
)

const (
	FONT_CHARSET_DEFAULT    = 1 // DEFAULT_CHARSET
	TRUETYPE_FONTTYPE        = 0x4
)

// ENUMLOGFONTExW + NEWTEXTMETRICEXW as passed to the EnumFontFamiliesEx
// callback. We only need the names and the font-type flags.
type enumLogFontExW struct {
	elfLogFont    LOGFONTW
	elfFullName   [64 + 4]uint16 // 64 WCHARs, 4-byte aligned
	elfStyle      [32]uint16
	elfScript     [32]uint16
}

type LOGFONTW struct {
	Height         int32
	Width          int32
	Escapement     int32
	Orientation    int32
	Weight         int32
	Italic         uint8
	Underline      uint8
	StrikeOut      uint8
	CharSet        uint8
	OutPrecision   uint8
	ClipPrecision  uint8
	Quality        uint8
	PitchAndFamily uint8
	FaceName       [32]uint16
}

type newTextMetricExW struct {
	// NEWTEXTMETRICW: 13 DWORDs + 3 BYTEs + padding; layout identical for
	// our purposes - we don't read it, only keep the struct size stable.
	_ [76]byte
}

var _ = newTextMetricExW{}

var monoFontList []string
var monoFontOnce sync.Once

// enumFontProc is the callback for EnumFontFamiliesExW: adds every
// TrueType monospaced face to monoFontList.
func enumFontProc(lpLogfont uintptr, lpntm uintptr, dwType uintptr, lParam uintptr) uintptr {
	if dwType&TRUETYPE_FONTTYPE == 0 {
		return 1 // keep enumerating: skip non-TrueType (bitmap/raster) fonts
	}
	elf := (*enumLogFontExW)(unsafe.Pointer(lpLogfont))
	// FIXED_PITCH bit is 0x01 in PitchAndFamily (0 = fixed-pitch; 1 = variable).
	if elf.elfLogFont.PitchAndFamily&0x01 != 0 {
		return 1 // not monospaced
	}
	name := syscall.UTF16ToString(elf.elfLogFont.FaceName[:])
	if name != "" && !seenFonts[name] {
		seenFonts[name] = true
		monoFontList = append(monoFontList, name)
	}
	return 1
}

var seenFonts = map[string]bool{}

func listMonospaceFonts() []string {
	monoFontOnce.Do(func() {
		hdc, _, _ := procCreateCompatibleDC.Call(0)
		if hdc == 0 {
			return
		}
		defer procDeleteDC.Call(hdc)

		lf := LOGFONTW{}
		lf.CharSet = FONT_CHARSET_DEFAULT
		// PitchAndFamily: FIXED_PITCH (2) | FF_DONTCARE (0). In LOGFONT for
		// enumeration, pitch bits: DEFAULT_PITCH=0, FIXED_PITCH=1, VARIABLE=2.
		lf.PitchAndFamily = 0x01 // FIXED_PITCH

		// The callback must be a syscall.Syscall-like function. golang-lazydll
		// syscall.NewCallback gives us one; wrap it here.
		cb := syscall.NewCallback(enumFontProc)
		procEnumFontFamiliesExW.Call(
			hdc,
			uintptr(unsafe.Pointer(&lf)),
			cb,
			0,
			0)
		sort.Strings(monoFontList)
	})
	return monoFontList
}

func (a *App) handleListFonts(c *gin.Context) {
	c.JSON(200, gin.H{"status": "ok", "fonts": listMonospaceFonts()})
}

func (a *App) handleSetBaud(c *gin.Context) {
	baudStr := c.PostForm("baud")
	baud, err := strconv.Atoi(baudStr)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Invalid baud rate"})
		return
	}
	a.config.Serial.Baud = baud
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleSetPort(c *gin.Context) {
	port := c.PostForm("port")
	if port != "" {
		a.config.Serial.Port = port
	}
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleSetMode(c *gin.Context) {
	mode := c.PostForm("mode")
	if mode == "ascii" || mode == "hex" {
		a.dataMode = mode
		a.broadcast(map[string]interface{}{"type": "mode", "mode": a.dataMode})
	}
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleClear(c *gin.Context) {
	a.broadcast(map[string]interface{}{"type": "clear"})
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleGetConfig(c *gin.Context) {
	c.JSON(200, gin.H{"config": a.config, "connected": a.isConnected, "mode": a.dataMode, "sendHistory": a.sendHistory})
}

func (a *App) handleSaveConfig(c *gin.Context) {
	var newConfig Config
	if err := c.ShouldBindJSON(&newConfig); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to parse configuration: " + err.Error()})
		return
	}

	// Apply defaults if missing
	if newConfig.Serial.Port == "" { newConfig.Serial.Port = "COM1" }
	if newConfig.Serial.Baud == 0 { newConfig.Serial.Baud = 9600 }
	if newConfig.Serial.Databits == 0 { newConfig.Serial.Databits = 8 }
	if newConfig.Serial.Stopbits == 0 { newConfig.Serial.Stopbits = 1 }
	if newConfig.Serial.Parity == "" { newConfig.Serial.Parity = "N" }
	if newConfig.UI.Font == "" { newConfig.UI.Font = "Cascadia Code" }
	if newConfig.UI.FontSize == 0 { newConfig.UI.FontSize = 14 }
	if newConfig.UI.Scrollback == 0 { newConfig.UI.Scrollback = DefaultScrollback }
	if newConfig.Log.Path == "" { newConfig.Log.Path = "./logs" }
	if newConfig.Highlight.Groups == nil { newConfig.Highlight.Groups = []string{"error:#ff0000", "warn:#ffa500", "ok:#00ff00"} }
	if newConfig.Theme.Name == "" { newConfig.Theme.Name = "Default" }

	// The UI form never posts these server-owned fields — carry them over
	// instead of wiping them (wiping the API key here made every MCP call 401
	// after any settings change, forcing users to re-register agents).
	newConfig.APIKey = a.config.APIKey
	newConfig.McpPort = a.config.McpPort
	a.config = newConfig
	file, err := os.Create(a.configFile)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to create config file: " + err.Error()})
		return
	}
	defer file.Close()
	if err := toml.NewEncoder(file).Encode(a.config); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to write config: " + err.Error()})
		return
	}
	baseFile, err := os.Create("config.toml")
	if err == nil {
		defer baseFile.Close()
		toml.NewEncoder(baseFile).Encode(a.config)
	}
	a.broadcast(map[string]interface{}{"type": "config", "config": a.config, "connected": a.isConnected, "mode": a.dataMode})
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleSend(c *gin.Context) {
	data := c.PostForm("data")
	if !a.isConnected || a.port == nil {
		c.JSON(200, gin.H{"status": "error", "message": "Serial port not connected"})
		return
	}

	var sendData []byte
	if a.dataMode == "hex" {
		clean := strings.ReplaceAll(data, " ", "")
		var err error
		sendData, err = hex.DecodeString(clean)
		if err != nil {
			c.JSON(200, gin.H{"status": "error", "message": "Invalid HEX data"})
			return
		}
	} else {
		sendData = []byte(data)
	}

	if len(sendData) == 0 {
		c.JSON(200, gin.H{"status": "error", "message": "Empty payload"})
		return
	}

	select {
	case a.writeChan <- sendData:
	default:
		c.JSON(200, gin.H{"status": "error", "message": "Write queue full"})
		return
	}

	if a.sessionLog != nil {
		a.sessionLog.Write(">>> " + logStripRegex.ReplaceAllString(string(sendData), "") + "\n")
	}

	if data != "" && (len(a.sendHistory) == 0 || a.sendHistory[len(a.sendHistory)-1] != data) {
		a.sendHistory = append(a.sendHistory, data)
		if len(a.sendHistory) > 100 {
			a.sendHistory = a.sendHistory[1:]
		}
	}
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) readData() {
	// Pin the stop channel at entry: swapping a.ioDone while an old
	// goroutine is mid-iteration must not strand it on the new channel.
	done := a.ioDone
	buf := make([]byte, 4096)
	deadCount := 0 // consecutive non-timeout read errors → port removed
	for {
		select {
		case <-done:
			return
		default:
		}
		if a.port == nil {
			return
		}
		n, err := a.port.Read(buf)
		if err != nil {
			if a.port == nil {
				return
			}
			if err == io.EOF {
				return
			}
			if strings.Contains(err.Error(), "timeout") {
				if n == 0 {
					deadCount = 0
					time.Sleep(10 * time.Millisecond)
					continue
				}
			} else {
				// Non-timeout errors on a USB CDC serial port are almost
				// always "device unplugged" (invalidated handle). Three in
				// a row means the port is gone — fall into reconnect-watch
				// mode instead of silently spinning forever.
				deadCount++
				if deadCount >= 3 {
					go a.watchForReconnect()
					return
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
		} else {
			deadCount = 0
		}
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			select {
			case a.receiveChan <- data:
			case <-done:
				return
			}
		}
	}
}

func (a *App) writeLoop() {
	done := a.ioDone // pinned; see readData
	for {
		select {
		case <-done:
			return
		case data := <-a.writeChan:
			if a.port == nil {
				continue
			}
			remaining := data
			for len(remaining) > 0 {
				n, err := a.port.Write(remaining)
				if err != nil {
					break
				}
				if n == 0 {
					time.Sleep(5 * time.Millisecond)
				}
				remaining = remaining[n:]
			}
		}
	}
}

func (a *App) processReceiver() {
	done := a.ioDone // pinned; see readData
	const flushInterval = 50 * time.Millisecond
	var pending []byte
	timer := time.NewTimer(flushInterval)
	timer.Stop()
	defer timer.Stop()

	for {
		select {
		case <-done:
			if len(pending) > 0 {
				a.processAndBroadcast(pending)
			}
			return
		case b := <-a.receiveChan:
			pending = append(pending, b...)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(flushInterval)
			for {
				idx := bytes.IndexByte(pending, '\n')
				if idx < 0 {
					break
				}
				line := pending[:idx+1]
				a.processAndBroadcast(line)
				pending = pending[idx+1:]
			}
		case <-timer.C:
			if len(pending) > 0 {
				a.processAndBroadcast(pending)
				pending = nil
			}
		}
	}
}

func (a *App) processAndBroadcast(data []byte) {
	if len(data) == 0 {
		return
	}
	a.apiAppend("rx", data) // agent ring buffer (raw bytes; agents strip ANSI themselves)
	var msg string
	if a.config.UI.Shell {
		msg = string(data)
	} else {
		if a.dataMode == "hex" {
			hexStr := hex.EncodeToString(data)
			var sb strings.Builder
			for i, r := range hexStr {
				if i > 0 && i%2 == 0 {
					sb.WriteByte(' ')
				}
				sb.WriteRune(r)
			}
			msg = sb.String()
		} else {
			msg = strings.ToValidUTF8(string(data), "")
		}
		if a.config.UI.Timestamp {
			timestamp := time.Now().Format("15:04:05.000")
			msg = fmt.Sprintf("[%s] %s", timestamp, msg)
		}
	}
	a.broadcast(map[string]interface{}{"type": "message", "message": msg})

	if a.sessionLog != nil {
		clean := logStripRegex.ReplaceAllString(string(data), "")
		if a.config.UI.Shell {
			a.sessionLog.Write(clean)
		} else if a.dataMode == "hex" {
			a.sessionLog.Write(msg + "\n")
		} else {
			a.sessionLog.Write(msg + "\n")
		}
	}

	if a.scriptEngine != nil && a.scriptEngine.isRunning {
		cleanData := ansiRegex.ReplaceAllString(string(data), "")
		select {
		case a.scriptEngine.serialDataChan <- cleanData:
		default:
		}
	}
}

func (a *App) loadConfig(baseConfigFile string) {
	if _, err := toml.DecodeFile(a.configFile, &a.config); err != nil {
		a.config.Serial.Port = "COM1"
		a.config.Serial.Baud = 9600
		a.config.Serial.Databits = 8
		a.config.Serial.Stopbits = 1
		a.config.Serial.Parity = "N"
		a.config.Log.Path = "./logs"
		a.config.UI.Font = "Cascadia Code"
		a.config.UI.FontSize = 14
		a.config.UI.Timestamp = true
		a.config.UI.Shell = true
		a.config.UI.Scrollback = DefaultScrollback
		a.config.Highlight.Groups = []string{"error:#ff0000", "warn:#ffa500", "ok:#00ff00"}
		a.config.Theme = GetDefaultTheme()
	}

	// Ensure defaults if partially missing
	if a.config.UI.Font == "" { a.config.UI.Font = "Cascadia Code" }
	if a.config.UI.FontSize == 0 { a.config.UI.FontSize = 14 }
	if a.config.UI.Scrollback == 0 { a.config.UI.Scrollback = DefaultScrollback }
	if a.config.Theme.Name == "" { a.config.Theme = GetDefaultTheme() }

	os.MkdirAll(a.config.Log.Path, 0755)
	os.MkdirAll("./scripts", 0755)

	// Generate an agent API key on first run (or if blank). Persisted into
	// the BASE config.toml so it survives restarts and multi-instance runs
	// (each instance works off a temp copy of this file).
	if a.config.APIKey == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err == nil {
			a.config.APIKey = hex.EncodeToString(b)
			// Merge into the base config without clobbering the rest of it:
			// decode base, set key, re-encode. If base doesn't exist yet,
			// this also materializes it.
			var baseCfg Config
			if _, err := toml.DecodeFile(baseConfigFile, &baseCfg); err != nil {
				baseCfg = a.config
			}
			baseCfg.APIKey = a.config.APIKey
			if f, err := os.Create(baseConfigFile); err == nil {
				toml.NewEncoder(f).Encode(baseCfg)
				f.Close()
			}
		}
	}
}

// ================= SCRIPT ENGINE IMPLEMENTATION =================

/**
 * @brief Creates a new ScriptEngine instance.
 */
func (a *App) NewScriptEngine() *ScriptEngine {
	return &ScriptEngine{
		app: a,
		serialDataChan: make(chan string, 100),
		isRunning: false,
	}
}

/**
 * @brief Registers custom Lua API functions.
 */
func (se *ScriptEngine) registerAPIs(L *lua.LState) {
	// send(data)
	L.SetGlobal("send", L.NewFunction(func(L *lua.LState) int {
		select {
		case <-se.ctx.Done():
			return 0
		default:
		}
		data := L.CheckString(1)
		if se.app.isConnected {
			select {
			case se.app.writeChan <- []byte(data):
			case <-se.ctx.Done():
			}
		}
		return 0
	}))

	// delay(ms)
	L.SetGlobal("delay", L.NewFunction(func(L *lua.LState) int {
		ms := L.CheckInt(1)
		select {
		case <-time.After(time.Duration(ms) * time.Millisecond):
		case <-se.ctx.Done():
		}
		return 0
	}))

	// log(msg)
	L.SetGlobal("log", L.NewFunction(func(L *lua.LState) int {
		msg := L.CheckString(1)
		se.app.scriptLogBroadcast(msg)
		return 0
	}))

	// wait(target, timeout_ms)
	L.SetGlobal("wait", L.NewFunction(func(L *lua.LState) int {
		target := L.CheckString(1)
		timeoutMs := L.CheckInt(2)
		timeout := time.Duration(timeoutMs) * time.Millisecond
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case data := <-se.serialDataChan:
				if strings.Contains(data, target) {
					L.Push(lua.LBool(true))
					return 1
				}
			case <-timer.C:
				L.Push(lua.LBool(false))
				return 1
			case <-se.ctx.Done():
				L.Push(lua.LBool(false))
				return 1
			}
		}
	}))
}

/**
 * @brief Runs a Lua script from file.
 */
func (se *ScriptEngine) Run(filename string) {
	se.mu.Lock()
	if se.isRunning {
		se.mu.Unlock()
		se.app.scriptLogBroadcast("⚠️ A script is already running.")
		return
	}
	se.isRunning = true
	se.currentScript = filename
	se.mu.Unlock()

	se.ctx, se.cancel = context.WithCancel(context.Background())
	L := lua.NewState()
	se.state = L
	se.registerAPIs(L)

	go func() {
		defer func() {
			se.mu.Lock()
			se.isRunning = false
			se.currentScript = ""
			se.mu.Unlock()
			L.Close()
			se.app.scriptLogBroadcast("🏁 Script execution finished.")
		}()

		if err := L.DoFile(filepath.Join("./scripts", filename)); err != nil {
			se.app.scriptLogBroadcast("❌ Script Error: " + err.Error())
			return
		}

		mainFn := L.GetGlobal("main")
		if mainFn.Type() == lua.LTFunction {
			if err := L.CallByParam(lua.P{Fn: mainFn, NRet: 0, Protect: true}); err != nil {
				se.app.scriptLogBroadcast("❌ Runtime Error: " + err.Error())
			}
		}
	}()
}

/**
 * @brief Stops the currently running script.
 */
func (se *ScriptEngine) Stop() {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.isRunning && se.cancel != nil {
		se.cancel()
		/* Mark stopped immediately: the script goroutine may take a moment to unwind
		(e.g. blocked inside send()/wait()); without this, a subsequent Run() is silently
		swallowed by the isRunning check while the old goroutine is still exiting. */
		se.isRunning = false
		se.app.scriptLogBroadcast("🛑 Script forcefully stopped.")
	}
}

// ================= SCRIPT & THEME HTTP HANDLERS =================

func (a *App) handleListScripts(c *gin.Context) {
	var scripts []string
	files, err := os.ReadDir("./scripts")
	if err == nil {
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(f.Name(), ".lua") {
				scripts = append(scripts, f.Name())
			}
		}
	}
	c.JSON(200, gin.H{"status": "ok", "scripts": scripts})
}

func (a *App) handleRunScript(c *gin.Context) {
	filename := c.PostForm("filename")
	if filename == "" {
		c.JSON(200, gin.H{"status": "error", "message": "No filename provided"})
		return
	}
	if a.scriptEngine == nil {
		a.scriptEngine = a.NewScriptEngine()
	}
	a.scriptEngine.Run(filename)
	c.JSON(200, gin.H{"status": "ok"})
}

func (a *App) handleStopScript(c *gin.Context) {
	if a.scriptEngine != nil {
		a.scriptEngine.Stop()
	}
	c.JSON(200, gin.H{"status": "ok"})
}

/**
 * @brief Handles log export to a user-specified file path.
 */
func (a *App) handleExportLog(c *gin.Context) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Invalid request: " + err.Error()})
		return
	}
	if req.Path == "" {
		c.JSON(200, gin.H{"status": "error", "message": "File path is required"})
		return
	}

	dir := filepath.Dir(req.Path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to create directory: " + err.Error()})
		return
	}

	if err := os.WriteFile(req.Path, []byte(req.Content), 0644); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to write file: " + err.Error()})
		return
	}

	c.JSON(200, gin.H{"status": "ok", "path": req.Path})
}

/**
 * @brief Copies the current session log file to a user-specified path.
 *        The frontend never assembles the content itself — zero main-thread cost.
 */
func (a *App) handleExportSession(c *gin.Context) {
	var req struct {
		Path string `json:"path"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Invalid request: " + err.Error()})
		return
	}
	if req.Path == "" {
		c.JSON(200, gin.H{"status": "error", "message": "File path is required"})
		return
	}
	src := a.sessionLog.Path()
	if src == "" {
		// Session already closed — fall back to the most recent log for this port.
		globDir := a.config.Log.Path
		if !filepath.IsAbs(globDir) {
			if exePath, err := os.Executable(); err == nil {
				globDir = filepath.Join(filepath.Dir(exePath), globDir)
			}
		}
		matches, _ := filepath.Glob(filepath.Join(globDir, sanitizeLogName(a.config.Serial.Port)+"_*.log"))
		if len(matches) > 0 {
			sort.Strings(matches)
			src = matches[len(matches)-1]
		}
	}
	if src == "" {
		c.JSON(200, gin.H{"status": "error", "message": "No session log available (was the port ever connected?)"})
		return
	}
	a.sessionLog.Flush() // ensure buffered lines are on disk before copying
	if err := copyFile(src, req.Path); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": "Failed to copy log: " + err.Error()})
		return
	}
	c.JSON(200, gin.H{"status": "ok", "path": req.Path, "source": src, "lines": nil})
}

// copyFile streams src to dst without loading it all into memory.
func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 1024*1024)
	_, err = io.CopyBuffer(out, in, buf)
	return err
}

/**
 * @brief Returns the default dark theme configuration.
 */
func GetDefaultTheme() Theme {
	return Theme{
		Name: "Default",
		Background: "#1e1e1e",
		Foreground: "#cccccc",
		Cursor: "#ffffff",
		Black: "#000000",
		Red: "#cd3131",
		Green: "#0dbc79",
		Yellow: "#e5e510",
		Blue: "#2472c8",
		Magenta: "#bc3fbc",
		Cyan: "#11a8cd",
		White: "#e5e5e5",
		BrightBlack: "#666666",
		BrightRed: "#f14c4c",
		BrightGreen: "#23d18b",
		BrightYellow: "#f5f543",
		BrightBlue: "#3b8eea",
		BrightMagenta: "#d670d6",
		BrightCyan: "#29b8db",
		BrightWhite: "#ffffff",
	}
}

// ================= LOG FILE MANAGER =================

/**
 * @brief OPENFILENAMEW structure for the native Windows file open dialog.
 */
type OPENFILENAMEW struct {
	LStructSize    uint32
	HwndOwner      syscall.Handle
	HInstance      syscall.Handle
	LpstrFilter    *uint16
	LpstrCustomFilter *uint16
	NMaxCustFilter uint32
	NFilterIndex   uint32
	LpstrFile      *uint16
	NMaxFile       uint32
	LpstrFileTitle *uint16
	NMaxFileTitle  uint32
	LpstrInitialDir *uint16
	LpstrTitle     *uint16
	Flags          uint32
	NFileOffset    uint16
	NFileExtension uint16
	LpstrDefExt    *uint16
	LCustData      uintptr
	LpfnHook       uintptr
	LpTemplateName *uint16
	PvReserved     unsafe.Pointer
	DwReserved     uint32
	FlagsEx        uint32
}

const (
	OFN_FILEMUSTEXIST = 0x1000
	OFN_HIDEREADONLY = 0x4
	OFN_PATHMUSTEXIST = 0x800
	OFN_OVERWRITEPROMPT = 0x2
)

/**
 * @brief LogFile holds an open file handle and its line byte-offset index.
 */
type LogFile struct {
	path       string
	file       *os.File
	lineIndex  []int64
	totalLines int
}

/**
 * @brief LogFileManager manages multiple open log files, keyed by tab ID.
 */
type LogFileManager struct {
	mu    sync.RWMutex
	files map[string]*LogFile
}

/**
 * @brief Creates a new LogFileManager instance.
 */
func NewLogFileManager() *LogFileManager {
	return &LogFileManager{
		files: make(map[string]*LogFile),
	}
}

/**
 * @brief Opens a file and builds its line index.
 */
func (m *LogFileManager) Open(tabID, path string) (*LogFile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.files[tabID]; ok {
		existing.file.Close()
		delete(m.files, tabID)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	lf := &LogFile{path: path, file: file}
	lf.lineIndex = buildLineIndex(file)
	lf.totalLines = len(lf.lineIndex)
	m.files[tabID] = lf
	return lf, nil
}

/**
 * @brief Reads a range of lines from the open file.
 */
func (m *LogFileManager) ReadLines(tabID string, start, end int) ([]string, error) {
	m.mu.RLock()
	lf, ok := m.files[tabID]
	m.mu.RUnlock()
	if !ok {
		log.Printf("ReadLines: tab %s not found", tabID)
		return nil, fmt.Errorf("log file not open for tab %s", tabID)
	}
	log.Printf("ReadLines: tab=%s range=[%d,%d) totalLines=%d", tabID, start, end, lf.totalLines)
	if start < 0 || end > lf.totalLines || start >= end {
		log.Printf("ReadLines: invalid range [%d, %d) totalLines=%d", start, end, lf.totalLines)
		return nil, fmt.Errorf("invalid range [%d, %d)", start, end)
	}
	return readLines(lf.file, lf.lineIndex, start, end)
}

/**
 * @brief Searches the entire file for lines matching a regex pattern.
 */
func (m *LogFileManager) Search(tabID, pattern string) ([]map[string]interface{}, error) {
	m.mu.RLock()
	lf, ok := m.files[tabID]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("log file not open for tab %s", tabID)
	}
	return searchLog(lf.file, pattern)
}

/**
 * @brief Closes a log file and frees its index.
 */
func (m *LogFileManager) Close(tabID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lf, ok := m.files[tabID]; ok {
		lf.file.Close()
		delete(m.files, tabID)
	}
}

/**
 * @brief Scans a file and builds a byte-offset index for each line start.
 */
func buildLineIndex(file *os.File) []int64 {
	file.Seek(0, 0)
	buf := make([]byte, 64*1024)
	index := []int64{0}
	var offset int64
	for {
		n, err := file.Read(buf)
		for i := 0; i < n; i++ {
			if buf[i] == '\n' {
				index = append(index, offset+int64(i)+1)
			}
		}
		offset += int64(n)
		if n == 0 || err != nil {
			break
		}
	}
	file.Seek(0, 0)
	return index
}

/**
 * @brief Reads lines [start, end) from the file using the line index.
 */
func readLines(file *os.File, index []int64, start, end int) ([]string, error) {
	startOffset := index[start]
	var endOffset int64
	if end < len(index) {
		endOffset = index[end]
	} else {
		info, _ := file.Stat()
		endOffset = info.Size()
	}
	log.Printf("readLines: offsets [%d, %d) len=%d", startOffset, endOffset, endOffset-startOffset)
	file.Seek(startOffset, 0)
	buf := make([]byte, endOffset-startOffset)
	n, err := file.Read(buf)
	log.Printf("readLines: read %d bytes, err=%v", n, err)
	if err != nil && err != io.EOF {
		return nil, err
	}
	text := string(buf[:n])
	lines := strings.Split(text, "\n")
	if len(lines) > (end - start) {
		lines = lines[:end-start]
	}
	log.Printf("readLines: returning %d lines", len(lines))
	return lines, nil
}

/**
 * @brief Searches the entire file for lines matching a regex pattern.
 */
func searchLog(file *os.File, pattern string) ([]map[string]interface{}, error) {
	if pattern == "" {
		return nil, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	file.Seek(0, 0)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	var results []map[string]interface{}
	lineNum := 0
	for scanner.Scan() {
		line := scanner.Text()
		if re.MatchString(line) {
			results = append(results, map[string]interface{}{
				"n":    lineNum,
				"text": line,
			})
			if len(results) >= 100000 {
				break
			}
		}
		lineNum++
	}
	file.Seek(0, 0)
	return results, scanner.Err()
}

// ================= LOG FILE HTTP HANDLERS =================

/**
 * @brief Receives file content from the frontend, writes to a temp file,
 *        and builds the line index.
 */
func (a *App) handleUploadLog(c *gin.Context) {
	var req struct {
		TabID   string `json:"tabId"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("serialzero_%s_%s", req.TabID, req.Name))
	log.Printf("Uploading log: tabId=%s, name=%s, size=%d, tmp=%s", req.TabID, req.Name, len(req.Content), tmpPath)
	if err := os.WriteFile(tmpPath, []byte(req.Content), 0644); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	lf, err := a.logManager.Open(req.TabID, tmpPath)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	c.JSON(200, gin.H{
		"status":     "ok",
		"totalLines": lf.totalLines,
	})
}

/**
 * @brief Opens a native Windows file dialog and returns the selected path.
 */
func (a *App) handleBrowseFile(c *gin.Context) {
	var modComdlg32 = syscall.NewLazyDLL("comdlg32.dll")
	var procGetOpenFileNameW = modComdlg32.NewProc("GetOpenFileNameW")

	filterStr := syscall.StringToUTF16("Log Files (*.log;*.txt)\x00*.log;*.txt\x00All Files (*.*)\x00*.*\x00\x00")
	fileBuf := make([]uint16, 32767)

	ofn := OPENFILENAMEW{
		LStructSize: uint32(unsafe.Sizeof(OPENFILENAMEW{})),
		HwndOwner:   syscall.Handle(appHwnd),
		LpstrFilter: &filterStr[0],
		LpstrFile:   &fileBuf[0],
		NMaxFile:    uint32(len(fileBuf)),
		Flags:       OFN_FILEMUSTEXIST | OFN_HIDEREADONLY | OFN_PATHMUSTEXIST,
	}

	ret, _, _ := procGetOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
	if ret == 0 {
		c.JSON(200, gin.H{"status": "ok", "path": ""})
		return
	}

	path := syscall.UTF16ToString(fileBuf)
	c.JSON(200, gin.H{"status": "ok", "path": path})
}

/**
 * @brief Opens a native Windows Save-As dialog and returns the chosen path.
 */
func (a *App) handleBrowseSaveFile(c *gin.Context) {
	// Catch any panic HERE and write it to serialzero.log — gin.Recovery()
	// returns 500 but its stack trace is lost under -H windowsgui, which is
	// exactly why this bug was invisible so far.
	defer func() {
		if r := recover(); r != nil {
			log.Printf("browsesavefile PANIC: %v\n%s", r, debug.Stack())
			c.JSON(200, gin.H{"status": "error", "message": fmt.Sprintf("panic: %v", r)})
		}
	}()
	log.Printf("browsesavefile: handler entered, appHwnd=%d", appHwnd)
	// The legacy GetSaveFileNameW is forwarded to the COM-based IFileDialog on
	// modern Windows; it silently fails unless this thread has initialized COM.
	// Gin worker goroutines never do, so init here.
	// Only pair CoUninitialize with a genuine S_OK — S_FALSE means the thread
	// was already initialized (someone else owns the balance).
	hr, _, _ := procCoInitializeEx.Call(0, uintptr(0x2)) // COINIT_APARTMENTTHREADED
	if hr == 0 {
		defer func() { procCoUninitialize.Call() }()
	}
	log.Printf("browsesavefile: CoInitializeEx hr=0x%x", hr)
	var modComdlg32 = syscall.NewLazyDLL("comdlg32.dll")
	var procGetSaveFileNameW = modComdlg32.NewProc("GetSaveFileNameW")

	var req struct {
		DefaultName string `json:"defaultName"`
	}
	_ = c.ShouldBindJSON(&req) // optional body

	// syscall.StringToUTF16 PANICS on the embedded NULs that Win32 filter
	// strings require (double-NUL-terminated list) — build it by hand.
	filterUTF16 := func(s string) []uint16 {
		u := make([]uint16, 0, len(s)+1)
		for _, r := range s {
			if r == 0 {
				u = append(u, 0)
			} else {
				u = append(u, utf16.Encode([]rune{r})...)
			}
		}
		return u
	}
	filterParts := []string{"Log Files (*.log;*.txt)", "\x00", "*.log;*.txt", "\x00", "All Files (*.*)", "\x00", "*.*", "\x00", "\x00"}
	var filterBuf []uint16
	for _, p := range filterParts {
		filterBuf = append(filterBuf, filterUTF16(p)...)
	}
	fileBuf := make([]uint16, 32767)
	if req.DefaultName != "" {
		// StringToUTF16 panics on embedded NULs; the frontend can send them
		// (e.g. a stale path in the input). Strip and cap the length.
		name := strings.ReplaceAll(req.DefaultName, "\x00", "")
		if len(name) > 4096 {
			name = name[:4096]
		}
		utf16s := syscall.StringToUTF16(name)
		copy(fileBuf, utf16s)
	}

	ofn := OPENFILENAMEW{
		LStructSize: uint32(unsafe.Sizeof(OPENFILENAMEW{})),
		HwndOwner:   syscall.Handle(appHwnd),
		LpstrFilter: &filterBuf[0],
		LpstrFile:   &fileBuf[0],
		NMaxFile:    uint32(len(fileBuf)),
		Flags:       OFN_OVERWRITEPROMPT | OFN_HIDEREADONLY | OFN_PATHMUSTEXIST,
	}

	ret, _, _ := procGetSaveFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
	if ret == 0 {
		// Distinguish "user cancelled" from a real failure (e.g. bad struct
		// layout, invalid owner HWND): 0 error code = cancel.
		procCommDlgExtendedError := modComdlg32.NewProc("CommDlgExtendedError")
		errCode, _, _ := procCommDlgExtendedError.Call()
		if errCode != 0 {
			c.JSON(200, gin.H{"status": "error", "message": fmt.Sprintf("dialog failed (CommDlg error %d)", errCode)})
			return
		}
		c.JSON(200, gin.H{"status": "ok", "path": ""})
		return
	}

	path := syscall.UTF16ToString(fileBuf)
	c.JSON(200, gin.H{"status": "ok", "path": path})
}

/**
 * @brief Opens a log file and builds its line index.
 */
func (a *App) handleOpenLog(c *gin.Context) {
	var req struct {
		TabID string `json:"tabId"`
		Path  string `json:"path"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	lf, err := a.logManager.Open(req.TabID, req.Path)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	c.JSON(200, gin.H{
		"status":     "ok",
		"totalLines": lf.totalLines,
		"fileSize":   getFileSize(req.Path),
	})
}

/**
 * @brief Reads a range of lines from an open log file.
 */
func (a *App) handleReadLog(c *gin.Context) {
	var req struct {
		TabID string `json:"tabId"`
		Start int    `json:"start"`
		End   int    `json:"end"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	lines, err := a.logManager.ReadLines(req.TabID, req.Start, req.End)
	log.Printf("ReadLog: tabId=%s, range=[%d,%d), lines=%d, err=%v", req.TabID, req.Start, req.End, len(lines), err)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	result := make([]map[string]interface{}, len(lines))
	for i, line := range lines {
		result[i] = map[string]interface{}{
			"n":    req.Start + i,
			"text": line,
		}
	}

	c.JSON(200, gin.H{"status": "ok", "lines": result})
}

/**
 * @brief Searches an open log file for lines matching a regex.
 */
func (a *App) handleSearchLog(c *gin.Context) {
	var req struct {
		TabID   string `json:"tabId"`
		Pattern string `json:"pattern"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	matches, err := a.logManager.Search(req.TabID, req.Pattern)
	if err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	c.JSON(200, gin.H{"status": "ok", "matches": matches})
}

/**
 * @brief Closes an open log file and frees its resources.
 */
func (a *App) handleCloseLog(c *gin.Context) {
	var req struct {
		TabID string `json:"tabId"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(200, gin.H{"status": "error", "message": err.Error()})
		return
	}

	a.logManager.Close(req.TabID)
	c.JSON(200, gin.H{"status": "ok"})
}

/**
 * @brief Returns the file size in bytes.
 */
func getFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}


// ================= MCP SERVER (agent tool access) =================
//
// Exposes the serial session as Model Context Protocol tools so agents
// (Claude Code, Claude Desktop, Cursor, …) can drive the terminal natively:
//
//	serialzero_status   — connection state + sequence watermark
//	serialzero_read     — incremental data since a sequence number (strip_ansi/contains/dir filters)
//	serialzero_send     — send data, optionally waiting for the response (expect)
//	serialzero_send_batch — sequential command list, each with its own expect
//	serialzero_wait     — block until a pattern appears in device output
//	serialzero_scan     — list available COM ports
//	serialzero_grep     — search the full session log (lossless history)
//	serialzero_connect  — open/re-open the serial port (self-recovery)
//	serialzero_script   — run/stop/list Lua automation scripts
//	serialzero_clear    — reset the buffer so reads start fresh
//
// Mounted at /mcp (Streamable HTTP transport) and guarded by the same
// api_key as the REST API. Register from a terminal:
//
//	claude mcp add --transport http serialzero http://localhost:8080/mcp \
//	  --header "Authorization: Bearer <api_key from config.toml>"

// mcpStatusSnapshot is a snapshot of connection state for tool outputs.
type mcpStatusSnapshot struct {
	Connected    bool   `json:"connected"`
	Reconnecting bool   `json:"reconnecting"`
	Port         string `json:"port"`
	Baud         int    `json:"baud"`
	RxSeq        int64  `json:"rx_seq"`
	RxDropped    int    `json:"rx_dropped"`
	DeviceIdleMs int64  `json:"device_idle_ms"` // ms since last device output; -1 = none yet
	LogFile      string `json:"log_file,omitempty"`
}

func (a *App) mcpStatus() mcpStatusSnapshot {
	a.mu.Lock()
	connected, reconnecting := a.isConnected, a.isReconnecting
	port, baud := a.config.Serial.Port, a.config.Serial.Baud
	a.mu.Unlock()
	a.apiMu.Lock()
	seq, dropped := a.rxSeq, a.rxDropped
	idleMs := int64(-1)
	if !a.lastRxAt.IsZero() {
		idleMs = time.Since(a.lastRxAt).Milliseconds()
	}
	a.apiMu.Unlock()
	var logFile string
	if a.sessionLog != nil {
		logFile = a.sessionLog.path
	}
	return mcpStatusSnapshot{Connected: connected, Reconnecting: reconnecting,
		Port: port, Baud: baud, RxSeq: seq, RxDropped: dropped, DeviceIdleMs: idleMs, LogFile: logFile}
}

//	mcpNewServer builds the MCP server with our tools.
func (a *App) mcpNewServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "serialzero", Title: "SerialZero", Version: "1.0.0"}, nil)

	// ---- serialzero_status ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_status",
		Description: "Get the serial connection status: connected state, port, baud, receive sequence watermark (rx_seq), ms since the last device output (device_idle_ms — use it to tell whether the device is quiet or hung), the session log file path, and whether any data was dropped from the ring buffer (rx_dropped). Call this first to learn rx_seq before reading data.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpStatusSnapshot, error) {
		return nil, a.mcpStatus(), nil
	})

	// ---- serialzero_read ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_read",
		Description: "Read new serial data incrementally. Pass 'since' = the 'next' value from the previous read (0 on first call). Returns entries with seq/timestamp/direction/data, plus 'next' for the next call. If 'truncated' is true the buffer wrapped and older entries were lost — switch to serialzero_grep on the session log instead of re-reading. 'strip_ansi' (default true) removes ANSI escapes and control chars from returned data. 'contains' filters to entries whose data includes that substring — when filtering, 'next' still advances past ALL scanned entries (filtered-out entries are consumed, never re-delivered), so keep passing the returned 'next' as-is. 'dir' filters by direction: rx (device output), tx (what was sent), or both (default).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Since     int64  `json:"since" jsonschema:"sequence number to continue from; use 0 on the first call"`
		Limit     int     `json:"limit,omitempty" jsonschema:"max entries to return (default 200)"`
		StripANSI *bool   `json:"strip_ansi,omitempty" jsonschema:"strip ANSI escapes and control chars from returned data (default true)"`
		Contains  string  `json:"contains,omitempty" jsonschema:"only return entries whose data contains this substring (the 'next' watermark still advances past skipped entries)"`
		Dir       string  `json:"dir,omitempty" jsonschema:"filter by direction: rx, tx, or both (default both)"`
	}) (*mcp.CallToolResult, any, error) {
		limit := in.Limit
		if limit <= 0 || limit > 2000 {
			limit = 200
		}
		entries, next, truncated := a.apiEntries(in.Since, limit)
		strip := in.StripANSI == nil || *in.StripANSI
		dir := in.Dir
		if dir != "rx" && dir != "tx" {
			dir = ""
		}
		filtered := make([]ApiEntry, 0, len(entries))
		for _, e := range entries {
			if dir != "" && e.Dir != dir {
				continue
			}
			data := e.Data
			if strip {
				data = logStripRegex.ReplaceAllString(data, "")
			}
			if in.Contains != "" && !strings.Contains(data, in.Contains) {
				continue
			}
			e.Data = data
			filtered = append(filtered, e)
		}
		return nil, map[string]any{
			"entries":    filtered, "next": next, "truncated": truncated,
			"connected":  a.isConnected,
		}, nil
	})

	// ---- serialzero_send ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_send",
		Description: "Send a command/data to the serial device, optionally waiting for the response in the same call. IMPORTANT line endings: most embedded device shells (Zephyr, MCU firmware, ...) execute on CARRIAGE RETURN — the default appends CRLF (\"\r\n\") which works for embedded shells (the CR executes the command) and for line-based console logs. If the device is a strict Linux-style shell, pass newline=\"\n\"; for raw byte data pass newline=\"none\". Rarely needed: newline=\"\r\" alone. Best practice: pair with 'expect' — e.g. send(data=\"uptime\", expect=\"uptime\") executes the command and returns its output in one call. Without 'expect', call serialzero_read afterwards.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Data            string `json:"data" jsonschema:"text/command to send to the device"`
		Newline         string `json:"newline,omitempty" jsonschema:"line ending to append; default CRLF (\"\r\n\" — works for embedded shells and console logs); \"\n\" for Linux-style shells, \"\r\" for CR-only shells, \"none\" for raw data"`
		AppendNewline   *bool  `json:"append_newline,omitempty" jsonschema:"deprecated alias from the old tool: true = default line ending, false = no line ending (prefer 'newline')"`
		Expect          string `json:"expect,omitempty" jsonschema:"optional substring to wait for in the device response; the call blocks until it appears or the timeout expires"`
		ExpectTimeoutMs int    `json:"expect_timeout_ms,omitempty" jsonschema:"timeout for 'expect' in milliseconds (default 5000, max 30000)"`
	}) (*mcp.CallToolResult, any, error) {
		newline := in.Newline
		if newline == "" && in.AppendNewline != nil {
			newline = map[bool]string{true: "", false: "none"}[*in.AppendNewline]
		}
		result, _ := a.mcpSendOne(ctx, in.Data, newline, in.Expect, in.ExpectTimeoutMs, true)
		return nil, result, nil
	})

	// ---- serialzero_send_batch ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_send_batch",
		Description: "Send a sequence of commands in ONE call — the batch equivalent of serialzero_send, each item optionally waiting for its own 'expect' pattern. Ideal for scripted regressions (e.g. play every prompt id and confirm each one) that would otherwise cost one tool call per item. Items run sequentially; execution stops at the first item whose expect times out (see the results array: items after the failing one are marked skipped). Each item: {data, newline, expect, expect_timeout_ms}. Keep batches <=20 items and expect timeouts small — total wall time is the sum of the items.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Items    []BatchItem `json:"items" jsonschema:"commands to send in order (max 20)"`
	}) (*mcp.CallToolResult, any, error) {
		a.mu.Lock()
		connected := a.isConnected && a.port != nil
		a.mu.Unlock()
		if !connected {
			return nil, map[string]any{"ok": false, "error": "serial port not connected"}, nil
		}
		if len(in.Items) > 20 {
			return nil, map[string]any{"ok": false, "error": "too many items (max 20)"}, nil
		}
		type itemResult struct {
			Data     string   `json:"data"`
			Sent     bool     `json:"sent"`
			Matched  []string `json:"matched,omitempty"`
			TimedOut bool     `json:"timed_out"`
			Note     string   `json:"note,omitempty"`
		}
		var results []itemResult
		skipped := false
		for _, it := range in.Items {
			if skipped {
				results = append(results, itemResult{Data: it.Data, Note: "skipped (earlier item failed)"})
				continue
			}
			sendRes, _ := a.mcpSendOne(ctx, it.Data, it.Newline, it.Expect, it.ExpectTimeoutMs, false)
			r := itemResult{Data: it.Data, Sent: sendRes["ok"] == true}
			if m, ok := sendRes["matched"]; ok {
				r.Matched, _ = m.([]string)
			}
			if t, ok := sendRes["timed_out"]; ok {
				r.TimedOut = t == true
			}
			if !r.Sent {
				r.Note = "send failed"
				skipped = true
			} else if it.Expect != "" && r.TimedOut {
				skipped = true
			}
			results = append(results, r)
		}
		ok := !skipped
		a.broadcast(map[string]interface{}{"type": "status", "message": fmt.Sprintf("🤖 agent batch: %d commands, %s", len(in.Items), map[bool]string{true: "all sent", false: "stopped early (see results)"}[ok])})
		return nil, map[string]any{"ok": ok, "results": results,
			"note": "items after the first failure are skipped; re-run from there, or drop expects if you just want fire-and-forget"}, nil
	})

	// ---- serialzero_wait ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_wait",
		Description: "Block until a device output line containing 'pattern' (substring) arrives, then return the matched lines — the efficient way to monitor the device (no polling). 'since' (default: current end) is the seq watermark to start watching from. 'timeout_ms' (default 5000, max 30000): on expiry returns timed_out=true plus the current 'next' watermark — keep waiting by re-calling with since=next. Only device output (rx) is matched.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Pattern   string `json:"pattern" jsonschema:"substring to watch for in device output"`
		TimeoutMs int    `json:"timeout_ms,omitempty" jsonschema:"how long to wait in milliseconds (default 5000, max 30000)"`
		Since     int64  `json:"since,omitempty" jsonschema:"seq watermark to start watching from; default is the current end of data"`
	}) (*mcp.CallToolResult, any, error) {
		if in.Pattern == "" {
			return nil, map[string]any{"ok": false, "error": "empty pattern"}, nil
		}
		timeoutMs := in.TimeoutMs
		if timeoutMs <= 0 || timeoutMs > 30000 {
			timeoutMs = 5000
		}
		since := in.Since
		if since <= 0 {
			a.apiMu.Lock()
			since = a.rxSeq
			a.apiMu.Unlock()
		}
		matches, next, timedOut := a.waitScan(ctx, since, in.Pattern, time.Duration(timeoutMs)*time.Millisecond)
		return nil, map[string]any{
			"matched": matches, "next": next, "timed_out": timedOut,
			"connected": a.isConnected,
		}, nil
	})

	// ---- serialzero_grep ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_grep",
		Description: "Search the on-disk session log (the complete, lossless record of this session — device output plus everything sent, '>>>' marks lines sent from the UI, '>>agent>' marks lines sent by the agent) for a substring. Use this to review history before your reads began, or after serialzero_read reports truncated=true (ring buffer wrapped). 'last_n_lines' (default 2000) bounds the scan to the tail of the log; 'context' adds surrounding lines. 'from_line' enables incremental grepping: pass the 'next_line' returned by the previous grep to only scan lines added since then (pair with clear's log rotation for clean epochs). Returns matching lines with line numbers and 'next_line' (total scanned lines — pass it back as from_line next time). Read-only.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Pattern     string `json:"pattern" jsonschema:"substring to search for in the session log"`
		LastNLines  int    `json:"last_n_lines,omitempty" jsonschema:"only scan the last N lines of the log (default 2000)"`
		Context     int    `json:"context,omitempty" jsonschema:"number of context lines around each match (default 0, max 5)"`
		FromLine    int    `json:"from_line,omitempty" jsonschema:"incremental mode: the 'next_line' from the previous grep — only scan lines after it"`
	}) (*mcp.CallToolResult, any, error) {
		if in.Pattern == "" {
			return nil, map[string]any{"ok": false, "error": "empty pattern"}, nil
		}
		lastN := in.LastNLines
		if lastN <= 0 {
			lastN = 2000
		}
		ctxLines := in.Context
		if ctxLines < 0 {
			ctxLines = 0
		}
		if ctxLines > 5 {
			ctxLines = 5
		}
		a.mu.Lock()
		logPath := ""
		if a.sessionLog != nil {
			logPath = a.sessionLog.path
		}
		a.mu.Unlock()
		if logPath == "" {
			return nil, map[string]any{"ok": false, "error": "no session log (not connected?)"}, nil
		}
		matches, scanned := grepSessionLog(logPath, in.Pattern, lastN, ctxLines, in.FromLine)
		nextLine := in.FromLine + scanned
		return nil, map[string]any{
			"ok": true, "log": logPath, "matches": matches,
			"scanned_lines": scanned, "next_line": nextLine,
			"note": "pass next_line back as from_line to grep only newer lines; line numbers are relative to the scanned tail",
		}, nil
	})

	// ---- serialzero_connect ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_connect",
		Description: "Open (or re-open) the serial port: use it after a disconnect to self-recover, or to switch port/baud. Omitted parameters keep their current values. Updates the UI connection state. Call serialzero_scan first to find the port name.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Port     string `json:"port,omitempty" jsonschema:"COM port name, e.g. COM3 (empty keeps current)"`
		Baud     int    `json:"baud,omitempty" jsonschema:"baud rate (0 keeps current)"`
		Databits int    `json:"databits,omitempty" jsonschema:"data bits 5-8 (0 keeps current)"`
		Stopbits int    `json:"stopbits,omitempty" jsonschema:"stop bits 1 or 2 (0 keeps current)"`
		Parity   string `json:"parity,omitempty" jsonschema:"N/E/O/M (empty keeps current)"`
	}) (*mcp.CallToolResult, any, error) {
		if a.isConnected {
			return nil, map[string]any{"ok": false, "error": "already connected — disconnect first, or just use it"}, nil
		}
		if a.isReconnecting {
			a.stopReconnectWatch()
		}
		if in.Port != "" {
			a.config.Serial.Port = in.Port
		}
		if in.Baud > 0 {
			a.config.Serial.Baud = in.Baud
		}
		if in.Databits >= 5 && in.Databits <= 8 {
			a.config.Serial.Databits = in.Databits
		}
		if in.Stopbits == 1 || in.Stopbits == 2 {
			a.config.Serial.Stopbits = in.Stopbits
		}
		if in.Parity == "N" || in.Parity == "E" || in.Parity == "O" || in.Parity == "M" {
			a.config.Serial.Parity = in.Parity
		}
		if err := a.connectCore(); err != nil {
			return nil, map[string]any{"ok": false, "error": err.Error()}, nil
		}
		a.broadcast(map[string]interface{}{"type": "status", "message": fmt.Sprintf("Serial port %s connected (agent)", a.config.Serial.Port)})
		a.broadcast(map[string]interface{}{"type": "config", "config": a.config, "connected": a.isConnected, "mode": a.dataMode})
		return nil, map[string]any{"ok": true, "port": a.config.Serial.Port, "baud": a.config.Serial.Baud}, nil
	})

	// ---- serialzero_scan ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_scan",
		Description: "List available serial (COM) ports on this machine.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		var ports []string
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE)
		if err == nil {
			defer k.Close()
			names, _ := k.ReadValueNames(0)
			for _, name := range names {
				val, _, err := k.GetStringValue(name)
				if err == nil {
					ports = append(ports, val)
				}
			}
			sort.Strings(ports)
		}
		return nil, map[string]any{"ports": ports}, nil
	})

	// ---- serialzero_script ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_script",
		Description: "Run, stop, or list Lua automation scripts (long-running loops, stress tests, scripted dump sequences — they keep running in the background without consuming your turns). action=list returns available scripts; action=run starts one (async — it returns immediately; poll with action=status or serialzero_read); action=status returns whether a script is running plus the last script console lines; action=stop stops it. Scripts live in ./scripts/ on the app's machine; script output goes to the script console and log lines can be read via status.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Action string `json:"action" jsonschema:"one of: list, run, stop, status"`
		Script string `json:"script,omitempty" jsonschema:"script filename for action=run, e.g. dump_max98388.lua"`
	}) (*mcp.CallToolResult, any, error) {
		switch in.Action {
		case "list":
			var scripts []string
			files, err := os.ReadDir("./scripts")
			if err == nil {
				for _, f := range files {
					if !f.IsDir() && strings.HasSuffix(f.Name(), ".lua") {
						scripts = append(scripts, f.Name())
					}
				}
			}
			return nil, map[string]any{"scripts": scripts, "note": "scripts run in the background; use action=status to check progress"}, nil
		case "run":
			if in.Script == "" {
				return nil, map[string]any{"ok": false, "error": "missing script filename"}, nil
			}
			if !strings.HasSuffix(in.Script, ".lua") || strings.ContainsAny(in.Script, "\\/:") || strings.Contains(in.Script, "..") {
				return nil, map[string]any{"ok": false, "error": "invalid script name — use a bare filename like dump_max98388.lua (list them with action=list)"}, nil
			}
			if _, err := os.Stat(filepath.Join("./scripts", in.Script)); err != nil {
				return nil, map[string]any{"ok": false, "error": "script not found — list with action=list"}, nil
			}
			if a.scriptEngine == nil {
				a.scriptEngine = a.NewScriptEngine()
			}
			a.scriptEngine.Run(in.Script)
			return nil, map[string]any{"ok": true, "note": "script started in the background; poll with action=status"}, nil
		case "stop":
			if a.scriptEngine != nil {
				a.scriptEngine.Stop()
			}
			return nil, map[string]any{"ok": true}, nil
		case "status":
			running, name := false, ""
			if a.scriptEngine != nil {
				a.scriptEngine.mu.Lock()
				running = a.scriptEngine.isRunning
				a.scriptEngine.mu.Unlock()
			}
			if running {
				name = a.scriptEngine.currentScript
			}
			a.scriptLogMu.Lock()
			log := append([]string(nil), a.scriptLogRing...)
			a.scriptLogMu.Unlock()
			return nil, map[string]any{"running": running, "script": name, "recent_log": log}, nil
		default:
			return nil, map[string]any{"ok": false, "error": "unknown action — use list, run, stop, or status"}, nil
		}
	})

	// ---- serialzero_clear ----
	mcp.AddTool(s, &mcp.Tool{
		Name:        "serialzero_clear",
		Description: "Start a fresh test epoch: resets the agent data buffer (sequence back to 0 — read with since=0 to see only new data) and by default also rotates the session log file, so serialzero_grep afterwards sees only this epoch. Does not touch the terminal display.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		RotateLog bool `json:"rotate_log,omitempty" jsonschema:"also close the current session log file and start a fresh one (default true) — greps after the clear see only the new session"`
	}) (*mcp.CallToolResult, any, error) {
		a.apiClear()
		rotate := in.RotateLog // default true for a clean testing epoch
		logPath := ""
		if rotate && a.sessionLog != nil {
			old := a.sessionLog.path
			a.mu.Lock()
			a.sessionLog.Close()
			a.sessionLog = StartSessionLog(a.config.Serial.Port, a.config.Log.Path, a.config.UI.Timestamp)
			a.mu.Unlock()
			if a.sessionLog != nil {
				logPath = a.sessionLog.path
			}
			a.broadcast(map[string]interface{}{"type": "status", "message": fmt.Sprintf("Session log rotated (%s → new file)", filepath.Base(old))})
		}
		note := "buffer cleared; read with since=0 to see only new data"
		if logPath != "" {
			note += "; new session log: " + logPath
		}
		return nil, map[string]any{"ok": true, "rx_seq": 0, "new_log": logPath, "note": note}, nil
	})

	return s
}

// mcpHTTPHandler returns the streamable-HTTP MCP handler wired to our app.
func (a *App) mcpHTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return a.mcpNewServer()
	}, &mcp.StreamableHTTPOptions{Stateless: true})
}
