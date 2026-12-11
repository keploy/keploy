//go:build windows

package utils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

var (
	kernel32DLL                   = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePseudoConsole       = kernel32DLL.NewProc("CreatePseudoConsole")
	procClosePseudoConsole        = kernel32DLL.NewProc("ClosePseudoConsole")
	procResizePseudoConsole       = kernel32DLL.NewProc("ResizePseudoConsole")
	procUpdateProcThreadAttribute = kernel32DLL.NewProc("UpdateProcThreadAttribute")
	procSetConsoleCtrlHandler     = kernel32DLL.NewProc("SetConsoleCtrlHandler")
)

// conptyAvailable reports whether this Windows version exposes the ConPTY APIs
// (Windows 10 version 1809 / Windows Server 2019 or later). Overridable in tests.
var conptyAvailable = defaultConPTYAvailable

func defaultConPTYAvailable() error {
	for _, proc := range []*windows.LazyProc{
		procCreatePseudoConsole,
		procClosePseudoConsole,
		procResizePseudoConsole,
	} {
		if err := proc.Find(); err != nil {
			return fmt.Errorf(
				"windows pseudo console (ConPTY) is required to run applications natively on Windows; upgrade to Windows 10 version 1809 / Windows Server 2019 or later (%s unavailable: %w)",
				proc.Name, err,
			)
		}
	}
	return nil
}

// conptySpawnMu serializes clearing CONSOLE_IGNORE_CTRL_C right before
// CreateProcess so concurrent spawns do not race on the process console flag.
var conptySpawnMu sync.Mutex

// stdoutVTMu ref-counts ENABLE_VIRTUAL_TERMINAL_PROCESSING on Keploy's stdout
// console handle across concurrent ConPTY sessions, restoring the original
// console mode once the last active session closes.
var (
	stdoutVTMu        sync.Mutex
	stdoutVTRefs      int
	stdoutVTHandle    windows.Handle
	stdoutVTSavedMode uint32
)

func acquireStdoutVTMode(dst *os.File) (keepSGR bool, release func()) {
	noop := func() {}
	if dst == nil || models.IsAnsiDisabled {
		return false, noop
	}
	h := windows.Handle(dst.Fd())

	stdoutVTMu.Lock()
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		// dst is a pipe, file, or otherwise not a Windows console.
		stdoutVTMu.Unlock()
		runtime.KeepAlive(dst)
		return false, noop
	}
	if stdoutVTRefs == 0 {
		if err := windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
			stdoutVTMu.Unlock()
			runtime.KeepAlive(dst)
			return false, noop
		}
		stdoutVTHandle = h
		stdoutVTSavedMode = mode
	}
	stdoutVTRefs++
	stdoutVTMu.Unlock()
	runtime.KeepAlive(dst)

	var once sync.Once
	return true, func() {
		once.Do(func() {
			stdoutVTMu.Lock()
			defer stdoutVTMu.Unlock()
			stdoutVTRefs--
			if stdoutVTRefs == 0 {
				_ = windows.SetConsoleMode(stdoutVTHandle, stdoutVTSavedMode)
				stdoutVTHandle = 0
				stdoutVTSavedMode = 0
			}
		})
	}
}

// windowsInterruptGrace is how long InterruptProcessTree waits on Windows for
// the tree to exit after its CTRL_C before it ends it with taskkill.
var windowsInterruptGrace = 10 * time.Second

// getConsoleWindowSize returns the visible window dimensions of dst when dst
// refers to a Windows console screen buffer.
func getConsoleWindowSize(dst *os.File) (windows.Coord, bool) {
	if dst == nil {
		return windows.Coord{}, false
	}
	var info windows.ConsoleScreenBufferInfo
	err := windows.GetConsoleScreenBufferInfo(windows.Handle(dst.Fd()), &info)
	runtime.KeepAlive(dst)
	if err != nil {
		return windows.Coord{}, false
	}
	cols := info.Window.Right - info.Window.Left + 1
	rows := info.Window.Bottom - info.Window.Top + 1
	if cols <= 0 || rows <= 0 {
		return windows.Coord{}, false
	}
	return windows.Coord{X: cols, Y: rows}, true
}

// consoleWindowSizeFn and resizePollInterval are test-hookable so Windows
// tests can verify the live-resize polling loop without resizing the host VM's
// own console window.
var (
	consoleWindowSizeFn = getConsoleWindowSize
	resizePollInterval  = 250 * time.Millisecond
)

// initialConPTYSize returns Keploy's current console dimensions when attached
// to a console, or a wide 2048x30 virtual console otherwise (detached / CI /
// pipe) so long lines and secrets are never hard-wrapped with CRLF by ConPTY.
func initialConPTYSize(dst *os.File) windows.Coord {
	const (
		defaultCols = 2048
		defaultRows = 30
	)
	if sz, ok := consoleWindowSizeFn(dst); ok {
		return sz
	}
	return windows.Coord{X: defaultCols, Y: defaultRows}
}

// conptySession owns the Win32 pseudo console, its I/O pipes, and the output
// pump for one running child launched via ExecuteCommand.
type conptySession struct {
	pid int

	hpcMu sync.Mutex
	hPC   windows.Handle

	termMu     sync.Mutex
	termHandle windows.Handle

	inMu     sync.Mutex
	inWrite  windows.Handle
	inClosed bool

	outRead  *os.File
	copy     *ChildOutputCopy
	pipeRead *os.File
	pipeCopy *ChildOutputCopy

	stdinMu   sync.Mutex
	stdinFile *os.File

	releaseVT func()

	resizeStop chan struct{}
	resizeDone chan struct{}

	resumed atomic.Bool

	exited    chan struct{}
	exitOnce  sync.Once
	closeOnce sync.Once
}

var (
	activeConPTYsMu sync.RWMutex
	activeConPTYs   = map[int]*conptySession{}
)

func registerConPTY(s *conptySession) {
	activeConPTYsMu.Lock()
	activeConPTYs[s.pid] = s
	activeConPTYsMu.Unlock()
}

func unregisterConPTY(pid int, s *conptySession) {
	activeConPTYsMu.Lock()
	if activeConPTYs[pid] == s {
		delete(activeConPTYs, pid)
	}
	activeConPTYsMu.Unlock()
}

func lookupConPTY(pid int) *conptySession {
	activeConPTYsMu.RLock()
	s := activeConPTYs[pid]
	activeConPTYsMu.RUnlock()
	return s
}

// sendCtrlC writes ASCII ETX (0x03) to the ConPTY input pipe so conhost.exe
// delivers a genuine CTRL_C_EVENT to the child process tree inside the pseudo
// console without touching Keploy's own console.
func (s *conptySession) sendCtrlC() error {
	s.inMu.Lock()
	defer s.inMu.Unlock()
	if s.inClosed || s.inWrite == 0 {
		return fmt.Errorf("pseudo console input for pid %d is closed", s.pid)
	}
	buf := []byte{0x03}
	var written uint32
	if err := windows.WriteFile(s.inWrite, buf, &written, nil); err != nil {
		return fmt.Errorf("write Ctrl+C to pseudo console for pid %d: %w", s.pid, err)
	}
	return nil
}

func (s *conptySession) closeInput() {
	s.inMu.Lock()
	if !s.inClosed && s.inWrite != 0 {
		s.inClosed = true
		_ = windows.CloseHandle(s.inWrite)
		s.inWrite = 0
	}
	s.inMu.Unlock()
}

func (s *conptySession) markExited() {
	s.exitOnce.Do(func() {
		close(s.exited)
	})
}

func (s *conptySession) hasExited() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}

func (s *conptySession) waitExited(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.exited:
		return true
	case <-timer.C:
		return false
	}
}

// resize propagates an updated console window size to the pseudo console.
// It is safe to call concurrently with exit/close (becomes a no-op once hPC
// has been closed).
func (s *conptySession) resize(size windows.Coord) error {
	if size.X <= 0 || size.Y <= 0 {
		return nil
	}
	s.hpcMu.Lock()
	defer s.hpcMu.Unlock()
	if s.hPC == 0 {
		return nil
	}
	return windows.ResizePseudoConsole(s.hPC, size)
}

// startResizeWatcher polls consoleDst's window dimensions while the session is
// live and forwards any size change to ResizePseudoConsole. When consoleDst is
// not a Windows console (CI, pipe, detached), no goroutine is started.
func (s *conptySession) startResizeWatcher(consoleDst *os.File, initial windows.Coord) {
	if _, ok := consoleWindowSizeFn(consoleDst); !ok {
		close(s.resizeDone)
		return
	}
	interval := resizePollInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	go func() {
		defer close(s.resizeDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		last := initial
		for {
			select {
			case <-s.exited:
				return
			case <-s.resizeStop:
				return
			case <-ticker.C:
				cur, ok := consoleWindowSizeFn(consoleDst)
				if ok && (cur.X != last.X || cur.Y != last.Y) {
					if err := s.resize(cur); err == nil {
						last = cur
					}
				}
			}
		}
	}()
}

// forceTerminate terminates the child via its PID-reuse-safe PROCESS_TERMINATE
// handle (never via OpenProcess by PID).
func (s *conptySession) forceTerminate() error {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.termHandle == 0 {
		return nil
	}
	if err := windows.TerminateProcess(s.termHandle, 1); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	return nil
}

func (s *conptySession) closeTermHandle() {
	s.termMu.Lock()
	h := s.termHandle
	s.termHandle = 0
	s.termMu.Unlock()
	if h != 0 {
		_ = windows.CloseHandle(h)
	}
}

func (s *conptySession) closeStdinFile() {
	s.stdinMu.Lock()
	f := s.stdinFile
	s.stdinFile = nil
	s.stdinMu.Unlock()
	if f != nil {
		// Cancel any blocked WriteFile (e.g. if an orphaned grandchild holds
		// stdinRead with >4 KiB buffered) before closing the write handle.
		_ = windows.CancelIoEx(windows.Handle(f.Fd()), nil)
		runtime.KeepAlive(f)
		_ = f.Close()
	}
}

// closeAfterExit releases the ConPTY and drains remaining child output.
// Per design, ClosePseudoConsole is called ONLY after the child process has
// exited (or been terminated on startup failure), and while the output reader
// goroutine is still actively reading outRead so conhost.exe cannot block
// flushing final output.
func (s *conptySession) closeAfterExit() {
	s.closeOnce.Do(func() {
		unregisterConPTY(s.pid, s)
		s.closeInput()
		s.closeStdinFile()
		s.closeTermHandle()

		// Stop the resize watcher before closing hPC so ResizePseudoConsole
		// can never race with ClosePseudoConsole.
		close(s.resizeStop)
		<-s.resizeDone

		s.hpcMu.Lock()
		hpc := s.hPC
		s.hPC = 0
		s.hpcMu.Unlock()

		hpcClosed := make(chan struct{})
		if hpc != 0 {
			go func() {
				windows.ClosePseudoConsole(hpc)
				close(hpcClosed)
			}()
		} else {
			close(hpcClosed)
		}

		// Wait briefly for conhost.exe to flush final bytes and reach EOF;
		// if an orphaned grandchild keeps a handle open, Drain wakes the
		// overlapped read without hanging ExecuteCommand.
		const flushWait = 250 * time.Millisecond
		drainCopy := func(cp *ChildOutputCopy) {
			if cp == nil {
				return
			}
			t := time.NewTimer(flushWait)
			defer t.Stop()
			select {
			case <-cp.Done():
			case <-t.C:
				cp.Drain()
			}
		}
		drainCopy(s.pipeCopy)
		drainCopy(s.copy)

		hpcTimer := time.NewTimer(flushWait)
		defer hpcTimer.Stop()
		select {
		case <-hpcClosed:
		case <-hpcTimer.C:
		}

		if s.releaseVT != nil {
			s.releaseVT()
		}
	})
}

// startInConPTY creates a Windows pseudo console and spawns cmd inside it via
// startApplicationWithSpawn. It returns the live session and the bound
// *os.Process handle for ExecuteCommand to wait on.
func startInConPTY(cmd *exec.Cmd, kind CmdType, stdin []byte, consoleDst *os.File, teeFn func() io.Writer) (*conptySession, *os.Process, error) {
	if err := conptyAvailable(); err != nil {
		return nil, nil, err
	}
	if cmd.Err != nil {
		return nil, nil, cmd.Err
	}

	var (
		createdSess *conptySession
		createdProc *os.Process
		createdSP   *SpawnedProcess
	)

	spawn := func(target *exec.Cmd, extraFlags uint32) (*SpawnedProcess, error) {
		if target == nil {
			return nil, errors.New("nil command passed to NativeProcessSpawn")
		}
		if createdSess != nil {
			return nil, errors.New("NativeProcessSpawn called more than once for the same command")
		}
		sess, proc, sp, err := spawnSingleConPTY(target, extraFlags, stdin, consoleDst, teeFn)
		if err != nil {
			return nil, err
		}
		createdSess = sess
		createdProc = proc
		createdSP = sp
		return sp, nil
	}

	if err := startApplicationWithSpawn(cmd, kind, spawn); err != nil {
		if createdSP != nil {
			_ = createdSP.Kill()
		}
		return nil, nil, err
	}
	if createdSess == nil || createdProc == nil {
		return nil, nil, errors.New("native app starter returned nil without calling NativeProcessSpawn")
	}
	if !createdSess.resumed.Load() {
		_ = createdSP.Kill()
		return nil, nil, errors.New("native app starter created process suspended without calling Resume")
	}
	return createdSess, createdProc, nil
}

func spawnSingleConPTY(cmd *exec.Cmd, extraFlags uint32, stdin []byte, consoleDst *os.File, teeFn func() io.Writer) (*conptySession, *os.Process, *SpawnedProcess, error) {
	if cmd.Err != nil {
		return nil, nil, nil, cmd.Err
	}

	// 1. ConPTY input pipe (non-inheritable; inRead handed to CreatePseudoConsole).
	var inRead, inWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, nil, nil, fmt.Errorf("create ConPTY input pipe: %w", err)
	}
	closeInRead := true
	defer func() {
		if closeInRead && inRead != 0 {
			_ = windows.CloseHandle(inRead)
		}
	}()

	// 2. ConPTY output pipe: overlapped named pipe with owner-only DACL so
	// Drain() can wake a blocked read via SetReadDeadline + PeekNamedPipe.
	outRead, outWrite, err := childConsolePipe()
	if err != nil {
		_ = windows.CloseHandle(inWrite)
		return nil, nil, nil, fmt.Errorf("create ConPTY output pipe: %w", err)
	}
	closeOutWrite := true
	defer func() {
		if closeOutWrite && outWrite != nil {
			_ = outWrite.Close()
		}
	}()

	// 3. Create the pseudo console (flags = 0: do not emit startup DSR queries).
	var hPC windows.Handle
	size := initialConPTYSize(consoleDst)
	err = windows.CreatePseudoConsole(size, inRead, windows.Handle(outWrite.Fd()), 0, &hPC)
	runtime.KeepAlive(outWrite)
	if err != nil {
		_ = windows.CloseHandle(inWrite)
		_ = outRead.Close()
		return nil, nil, nil, fmt.Errorf("CreatePseudoConsole: %w", err)
	}
	// Close parent copies of the ConPTY-side handles immediately once
	// CreatePseudoConsole has duplicated them into conhost.exe.
	_ = windows.CloseHandle(inRead)
	closeInRead = false
	_ = outWrite.Close()
	closeOutWrite = false

	cleanupPreSpawn := func() {
		_ = windows.CloseHandle(inWrite)
		// Close outRead BEFORE ClosePseudoConsole so conhost.exe cannot block
		// flushing output into an unread pipe on pre-spawn error paths.
		_ = outRead.Close()
		windows.ClosePseudoConsole(hPC)
	}

	// 4. Child standard handles:
	// - When len(stdin) > 0 (e.g. `docker compose -f -` YAML): attach a
	//   dedicated raw stdin pipe plus a dedicated stdout/stderr pipe via
	//   PROC_THREAD_ATTRIBUTE_HANDLE_LIST so stdin is never echoed/CRLF-mangled
	//   and receives clean EOF.
	// - When len(stdin) == 0 (the normal native app path): attach NUL as
	//   StdInput (via PROC_THREAD_ATTRIBUTE_HANDLE_LIST) while leaving
	//   StdOutput and StdErr zero under STARTF_USESTDHANDLES. ConPTY still
	//   binds StdOutput/StdErr to CONOUT$ (preserving isatty, GetConsoleMode,
	//   and colours while never inheriting redirected parent pipes under sshd,
	//   CI, or VS Code), and NUL stdin gives immediate EOF to input()/npx
	//   prompts AND lets cmd.exe's "Terminate batch job (Y/N)?" on .cmd/.bat
	//   wrappers (npm, npx, yarn, pnpm, mvnw.cmd, gradlew.bat) exit cleanly in
	//   milliseconds after 0x03 without hanging.
	hasStdin := len(stdin) > 0
	var (
		nulHandle    windows.Handle
		stdinRead    windows.Handle
		stdinWrite   windows.Handle
		pipeOutRead  *os.File
		pipeOutWrite *os.File
	)
	cleanupStdinPipes := func() {
		if nulHandle != 0 {
			_ = windows.CloseHandle(nulHandle)
			nulHandle = 0
		}
		if stdinRead != 0 {
			_ = windows.CloseHandle(stdinRead)
			stdinRead = 0
		}
		if stdinWrite != 0 {
			_ = windows.CloseHandle(stdinWrite)
			stdinWrite = 0
		}
		if pipeOutWrite != nil {
			_ = pipeOutWrite.Close()
			pipeOutWrite = nil
		}
		if pipeOutRead != nil {
			_ = pipeOutRead.Close()
			pipeOutRead = nil
		}
	}
	if hasStdin {
		// Create non-inheritable pipe handles first, then mark only stdinRead
		// inheritable so a concurrent CreateProcess cannot inherit stdinWrite
		// and prevent clean EOF on the child's stdin.
		if err := windows.CreatePipe(&stdinRead, &stdinWrite, nil, 0); err != nil {
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("create child stdin pipe: %w", err)
		}
		if err := windows.SetHandleInformation(stdinRead, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("mark child stdin read end inheritable: %w", err)
		}
		pipeOutRead, pipeOutWrite, err = childConsolePipe()
		if err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("create child stdout pipe for stdin command: %w", err)
		}
		err = windows.SetHandleInformation(windows.Handle(pipeOutWrite.Fd()), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT)
		runtime.KeepAlive(pipeOutWrite)
		if err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("mark child stdout pipe inheritable: %w", err)
		}
	} else {
		nulPath, nerr := windows.UTF16PtrFromString("NUL")
		if nerr != nil {
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("encode NUL path: %w", nerr)
		}
		nulHandle, err = windows.CreateFile(
			nulPath,
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil,
			windows.OPEN_EXISTING,
			0,
			0,
		)
		if err != nil {
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("open NUL for child stdin: %w", err)
		}
		if err := windows.SetHandleInformation(nulHandle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("mark NUL stdin handle inheritable: %w", err)
		}
	}

	// 5. Build STARTUPINFOEXW with PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE and
	// PROC_THREAD_ATTRIBUTE_HANDLE_LIST.
	al, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer al.Delete()

	// Win32 UpdateProcThreadAttribute expects the HPCON handle value directly
	// as lpValue (not &hPC), with cbSize = sizeof(HPCON). Calling the kernel32
	// proc with uintptr(hPC) avoids unsafe.Pointer(uintptr) conversion.
	if err := updatePseudoConsoleAttr(al.List(), hPC); err != nil {
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("UpdateProcThreadAttribute(PSEUDOCONSOLE): %w", err)
	}

	var si windows.StartupInfoEx
	si.Cb = uint32(unsafe.Sizeof(si))
	si.ProcThreadAttributeList = al.List()
	si.Flags = windows.STARTF_USESTDHANDLES

	inheritHandles := true
	var inheritList []windows.Handle
	if hasStdin {
		pipeOutWriteHandle := windows.Handle(pipeOutWrite.Fd())
		si.StdInput = stdinRead
		si.StdOutput = pipeOutWriteHandle
		si.StdErr = pipeOutWriteHandle
		inheritList = []windows.Handle{stdinRead, pipeOutWriteHandle}
	} else {
		// StdOutput and StdErr remain 0 so ConPTY binds them to CONOUT$.
		si.StdInput = nulHandle
		inheritList = []windows.Handle{nulHandle}
	}
	if err := al.Update(
		windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&inheritList[0]),
		uintptr(len(inheritList))*unsafe.Sizeof(inheritList[0]),
	); err != nil {
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("UpdateProcThreadAttribute(HANDLE_LIST): %w", err)
	}

	// 6. Prepare application name, command line, environment block, and dir.
	var appNamePtr *uint16
	if cmd.Path != "" {
		appNamePtr, err = windows.UTF16PtrFromString(cmd.Path)
		if err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("encode command path: %w", err)
		}
	}
	cmdLineStr := ""
	if cmd.SysProcAttr != nil {
		cmdLineStr = cmd.SysProcAttr.CmdLine
	}
	if cmdLineStr == "" {
		cmdLineStr = windows.ComposeCommandLine(cmd.Args)
	}
	cmdLineUTF16, err := windows.UTF16FromString(cmdLineStr)
	if err != nil {
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("encode command line: %w", err)
	}

	var envUTF16 []uint16
	var envPtr *uint16
	if len(cmd.Env) > 0 {
		envUTF16, err = createWindowsEnvBlock(cmd.Env)
		if err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("encode environment block: %w", err)
		}
		if len(envUTF16) > 0 {
			envPtr = &envUTF16[0]
		}
	}

	var dirPtr *uint16
	if cmd.Dir != "" {
		dirPtr, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			cleanupStdinPipes()
			cleanupPreSpawn()
			return nil, nil, nil, fmt.Errorf("encode working directory: %w", err)
		}
	}

	// Strip CREATE_NEW_PROCESS_GROUP: inside ConPTY the child already has its
	// own isolated console, and CREATE_NEW_PROCESS_GROUP sets
	// CONSOLE_IGNORE_CTRL_C which would block 0x03 CTRL_C_EVENT delivery.
	creationFlags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT) |
		(extraFlags &^ uint32(windows.CREATE_NEW_PROCESS_GROUP))

	// 7. Clear inherited CONSOLE_IGNORE_CTRL_C before CreateProcess so a child
	// launched from sshd, CI, or a CREATE_NEW_PROCESS_GROUP parent still
	// receives 0x03 as CTRL_C_EVENT inside its ConPTY.
	var pi windows.ProcessInformation
	conptySpawnMu.Lock()
	_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)
	err = windows.CreateProcess(
		appNamePtr,
		&cmdLineUTF16[0],
		nil,
		nil,
		inheritHandles,
		creationFlags,
		envPtr,
		dirPtr,
		&si.StartupInfo,
		&pi,
	)
	conptySpawnMu.Unlock()
	runtime.KeepAlive(al)
	runtime.KeepAlive(inheritList)
	runtime.KeepAlive(cmdLineUTF16)
	runtime.KeepAlive(envUTF16)
	if err != nil {
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("CreateProcess in ConPTY: %w", err)
	}

	// Close parent copies of inherited NUL/stdin/stdout handles immediately.
	if nulHandle != 0 {
		_ = windows.CloseHandle(nulHandle)
		nulHandle = 0
	}
	if stdinRead != 0 {
		_ = windows.CloseHandle(stdinRead)
		stdinRead = 0
	}
	if pipeOutWrite != nil {
		_ = pipeOutWrite.Close()
		pipeOutWrite = nil
	}

	// Duplicate a PID-reuse-safe PROCESS_TERMINATE handle while pi.Process is
	// still open so Kill() and WaitDelay fallback never need OpenProcess(pid).
	var termHandle windows.Handle
	currProc := windows.CurrentProcess()
	_ = windows.DuplicateHandle(currProc, pi.Process, currProc, &termHandle, windows.PROCESS_TERMINATE, false, 0)

	// Bind a real *os.Process while pi.Process is still open so the PID cannot
	// be reused before OpenProcess completes.
	osProc, err := os.FindProcess(int(pi.ProcessId))
	if err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		if termHandle != 0 {
			_ = windows.CloseHandle(termHandle)
		}
		cleanupStdinPipes()
		cleanupPreSpawn()
		return nil, nil, nil, fmt.Errorf("bind process %d: %w", pi.ProcessId, err)
	}
	cmd.Process = osProc

	// 8. Start the output pump (VT filter -> ChildOutputWriter redaction -> sinks).
	keepSGR, releaseVT := acquireStdoutVTMode(consoleDst)
	var teeDst io.Writer
	if teeFn != nil {
		teeDst = teeFn()
	}

	var (
		outCopy  *ChildOutputCopy
		pipeCopy *ChildOutputCopy
	)
	if hasStdin {
		// Child stdout/stderr flow over pipeOutRead; drain outRead to discard
		// so conhost.exe can never stall on an unread ConPTY output pipe.
		outWriter := newConPTYOutputWriter(consoleDst, teeDst, keepSGR)
		pipeCopy = startChildOutputCopyCustom(outWriter, pipeOutRead, true)
		go func() {
			<-pipeCopy.Done()
			_ = pipeOutRead.Close()
		}()
		discardWriter := newConPTYOutputWriter(io.Discard, nil, false)
		outCopy = startChildOutputCopyCustom(discardWriter, outRead, true)
		go func() {
			<-outCopy.Done()
			_ = outRead.Close()
		}()
	} else {
		outWriter := newConPTYOutputWriter(consoleDst, teeDst, keepSGR)
		outCopy = startChildOutputCopyCustom(outWriter, outRead, true)
		go func() {
			<-outCopy.Done()
			_ = outRead.Close()
		}()
	}

	var stdinFile *os.File
	var stdinData []byte
	if hasStdin && stdinWrite != 0 {
		stdinFile = os.NewFile(uintptr(stdinWrite), "keploy-child-stdin")
		stdinWrite = 0
		stdinData = append([]byte(nil), stdin...)
	}

	sess := &conptySession{
		pid:        int(pi.ProcessId),
		hPC:        hPC,
		termHandle: termHandle,
		inWrite:    inWrite,
		outRead:    outRead,
		copy:       outCopy,
		pipeRead:   pipeOutRead,
		pipeCopy:   pipeCopy,
		stdinFile:  stdinFile,
		releaseVT:  releaseVT,
		resizeStop: make(chan struct{}),
		resizeDone: make(chan struct{}),
		exited:     make(chan struct{}),
	}
	var feedOnce sync.Once
	var startStdinFeed func()
	if stdinFile != nil {
		startStdinFeed = func() {
			feedOnce.Do(func() {
				go func() {
					_, _ = stdinFile.Write(stdinData)
					sess.closeStdinFile()
				}()
			})
		}
	}
	registerConPTY(sess)
	sess.startResizeWatcher(consoleDst, size)

	// 9. Handle ownership for pi.Thread and pi.Process:
	// - Non-suspended spawn: close both immediately and start stdin feed now.
	// - Suspended spawn: keep both under handleMu across Resume/Kill so Win32
	//   handle operations and handle closure can never race, and start stdin
	//   feed only once Resume succeeds (so Kill on a suspended child closes
	//   stdin cleanly without leaking a blocked write goroutine).
	suspended := (extraFlags & windows.CREATE_SUSPENDED) != 0
	var (
		handleMu      sync.Mutex
		procHandle    = pi.Process
		threadHandle  = pi.Thread
		handlesClosed bool
		killOnce      sync.Once
	)
	closeSpawnHandlesLocked := func() {
		if !handlesClosed {
			handlesClosed = true
			if threadHandle != 0 {
				_ = windows.CloseHandle(threadHandle)
				threadHandle = 0
			}
			if procHandle != 0 {
				_ = windows.CloseHandle(procHandle)
				procHandle = 0
			}
		}
	}
	if !suspended {
		sess.resumed.Store(true)
		handleMu.Lock()
		closeSpawnHandlesLocked()
		handleMu.Unlock()
		if startStdinFeed != nil {
			startStdinFeed()
		}
	}

	sp := &SpawnedProcess{
		PID: pi.ProcessId,
		Resume: func() error {
			handleMu.Lock()
			if handlesClosed || threadHandle == 0 {
				handleMu.Unlock()
				return nil
			}
			if _, rerr := windows.ResumeThread(threadHandle); rerr != nil {
				handleMu.Unlock()
				return fmt.Errorf("ResumeThread(%d): %w", pi.ProcessId, rerr)
			}
			sess.resumed.Store(true)
			closeSpawnHandlesLocked()
			handleMu.Unlock()
			if startStdinFeed != nil {
				startStdinFeed()
			}
			return nil
		},
		Kill: func() error {
			var kerr error
			killOnce.Do(func() {
				handleMu.Lock()
				if procHandle != 0 {
					if terr := windows.TerminateProcess(procHandle, 1); terr != nil && !errors.Is(terr, windows.ERROR_ACCESS_DENIED) {
						kerr = terr
					}
					closeSpawnHandlesLocked()
					handleMu.Unlock()
				} else {
					closeSpawnHandlesLocked()
					handleMu.Unlock()
					kerr = sess.forceTerminate()
				}
				_, _ = osProc.Wait()
				sess.markExited()
				sess.closeAfterExit()
			})
			return kerr
		},
	}

	return sess, osProc, sp, nil
}

func updatePseudoConsoleAttr(attrList *windows.ProcThreadAttributeList, hPC windows.Handle) error {
	r1, _, err := procUpdateProcThreadAttribute.Call(
		uintptr(unsafe.Pointer(attrList)),
		0,
		uintptr(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE),
		uintptr(hPC),
		unsafe.Sizeof(hPC),
		0,
		0,
	)
	if r1 == 0 {
		if err != nil && !errors.Is(err, windows.ERROR_SUCCESS) {
			return err
		}
		return errors.New("UpdateProcThreadAttribute returned FALSE")
	}
	return nil
}

// createWindowsEnvBlock encodes env ("KEY=VALUE" entries) into a sorted,
// case-insensitively deduplicated (last-wins) UTF-16 double-NUL-terminated
// Windows environment block.
func createWindowsEnvBlock(env []string) ([]uint16, error) {
	type entry struct {
		upperKey string
		raw      string
	}
	dedup := make(map[string]int, len(env))
	list := make([]entry, 0, len(env))
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, fmt.Errorf("environment entry contains NUL byte")
		}
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			// Skip malformed entries, preserving special Windows drive-letter
			// entries like "=C:=C:\foo" only if they have a second '='.
			if len(kv) > 1 && kv[0] == '=' {
				if eq2 := strings.IndexByte(kv[1:], '='); eq2 > 0 {
					eq = eq2 + 1
				} else {
					continue
				}
			} else {
				continue
			}
		}
		uk := strings.ToUpper(kv[:eq])
		if idx, exists := dedup[uk]; exists {
			list[idx].raw = kv
		} else {
			dedup[uk] = len(list)
			list = append(list, entry{upperKey: uk, raw: kv})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].upperKey < list[j].upperKey
	})

	var block []uint16
	for _, e := range list {
		u16, err := windows.UTF16FromString(e.raw)
		if err != nil {
			return nil, err
		}
		block = append(block, u16...)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}

// isWindowsProcessRunning checks PID liveness directly via OpenProcess +
// GetExitCodeProcess without spawning PowerShell.
func isWindowsProcessRunning(pid int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	const stillActive = 259
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false, err
	}
	if code != stillActive {
		return false, nil
	}
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return true, nil
	}
	return ev == uint32(windows.WAIT_TIMEOUT), nil
}

func waitForWindowsProcessExit(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ms := uint32(timeout / time.Millisecond)
	if ms == 0 {
		ms = 1
	}
	_, _ = windows.WaitForSingleObject(h, ms)
}

// listWindowsDescendants returns a compact debug summary of descendant PIDs
// and image names (never command lines) using CreateToolhelp32Snapshot.
func listWindowsDescendants(rootPID uint32) string {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	type procInfo struct {
		pid  uint32
		ppid uint32
		name string
	}
	byParent := make(map[uint32][]procInfo)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return ""
	}
	for {
		byParent[pe.ParentProcessID] = append(byParent[pe.ParentProcessID], procInfo{
			pid:  pe.ProcessID,
			ppid: pe.ParentProcessID,
			name: windows.UTF16ToString(pe.ExeFile[:]),
		})
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}

	var b strings.Builder
	queue := []uint32{rootPID}
	seen := map[uint32]bool{rootPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range byParent[cur] {
			if seen[ch.pid] {
				continue
			}
			seen[ch.pid] = true
			if b.Len() > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s(pid=%d,ppid=%d)", ch.name, ch.pid, ch.ppid)
			queue = append(queue, ch.pid)
		}
	}
	return b.String()
}

// stopWindowsProcessTree stops a Windows child process tree cleanly:
//  1. Write 0x03 (CTRL_C_EVENT) into the child's ConPTY input pipe (the only
//     graceful stop signal), and wait up to windowsInterruptGrace on the
//     session exit signal.
//  2. If still alive after the grace period (or if no ConPTY session exists),
//     force-terminate the tree with taskkill /PID <ppid> /T /F and report why
//     Keploy had to kill it.
//
// ClosePseudoConsole is never called here; ExecuteCommand closes it only after
// the process has exited.
func stopWindowsProcessTree(logger *zap.Logger, ppid int, sig syscall.Signal) (string, error) {
	logger.Debug("Interrupting process tree on windows", zap.Int("pid", ppid), zap.String("signal", sig.String()))

	if logger.Core().Enabled(zap.DebugLevel) {
		if desc := listWindowsDescendants(uint32(ppid)); desc != "" {
			logger.Debug("Descendant processes before stop", zap.Int("parent_pid", ppid), zap.String("descendants", desc))
		}
	}

	sess := lookupConPTY(ppid)
	why := fmt.Sprintf("it had not exited %s after keploy's CTRL_C (the grace keploy's stop gives it on Windows), so keploy killed it", windowsInterruptGrace)

	if sig == syscall.SIGINT {
		if err := SendSignal(logger, -ppid, sig); err == nil {
			if sess != nil {
				if sess.waitExited(windowsInterruptGrace) {
					return "", nil
				}
			} else {
				waitForWindowsProcessExit(ppid, windowsInterruptGrace)
				if running, rerr := isWindowsProcessRunning(ppid); rerr == nil && !running {
					return "", nil
				}
			}
		} else {
			logger.Debug("failed to send ConPTY Ctrl+C", zap.Int("pid", ppid), zap.Error(err))
			why = fmt.Sprintf("keploy could not send it a CTRL_C (%v), so keploy killed it", err)
		}
	} else {
		why = fmt.Sprintf("keploy cannot send %s on Windows, so keploy killed it", sig)
	}

	// If the session already exited while we were transitioning, do not kill.
	if sess != nil && sess.hasExited() {
		return "", nil
	}

	running, err := isWindowsProcessRunning(ppid)
	if err != nil {
		logger.Debug("failed to check process state before forced taskkill", zap.Int("pid", ppid), zap.Error(err))
		why = fmt.Sprintf("%s; and keploy could not read whether it had exited (%v)", strings.TrimSuffix(why, ", so keploy killed it"), err) + ", so keploy killed it"
	}
	var killed string
	if running || err != nil {
		killed = why
		forcedCmd := exec.Command("taskkill", "/PID", strconv.Itoa(ppid), "/T", "/F")
		if output, ferr := forcedCmd.CombinedOutput(); ferr != nil {
			stillRunning, rerr := isWindowsProcessRunning(ppid)
			if rerr != nil || stillRunning {
				logger.Error("taskkill forced failed", zap.Int("pid", ppid), zap.Error(ferr), zap.String("output", string(output)))
				killed = fmt.Sprintf("%s, and its taskkill /F failed (%v)", why, ferr)
			} else {
				logger.Debug("taskkill forced returned error after process already exited", zap.Int("pid", ppid), zap.Error(ferr), zap.String("output", string(output)))
			}
		} else {
			logger.Debug("taskkill forced succeeded", zap.Int("pid", ppid), zap.String("output", string(output)))
		}
	}

	if sess != nil {
		sess.waitExited(3 * time.Second)
	} else {
		waitForWindowsProcessExit(ppid, 3*time.Second)
	}

	if logger.Core().Enabled(zap.DebugLevel) {
		if desc := listWindowsDescendants(uint32(ppid)); desc != "" {
			logger.Debug("Descendant processes after stop", zap.Int("parent_pid", ppid), zap.String("descendants", desc))
		}
	}

	return killed, nil
}
