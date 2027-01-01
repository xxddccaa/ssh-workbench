//go:build windows

package localpty

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/terminals"
)

var (
	kernel32DLL                   = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePseudoConsole       = kernel32DLL.NewProc("CreatePseudoConsole")
	procResizePseudoConsole       = kernel32DLL.NewProc("ResizePseudoConsole")
	procClosePseudoConsole        = kernel32DLL.NewProc("ClosePseudoConsole")
	procUpdateProcThreadAttribute = kernel32DLL.NewProc("UpdateProcThreadAttribute")

	conptySupportOnce sync.Once
	conptySupported   bool
)

// Supported reports whether this Windows host exposes the ConPTY APIs
// (Windows 10 1809 / Server 2019 and newer).
func Supported() bool {
	conptySupportOnce.Do(func() {
		conptySupported = procCreatePseudoConsole.Find() == nil &&
			procResizePseudoConsole.Find() == nil &&
			procClosePseudoConsole.Find() == nil &&
			procUpdateProcThreadAttribute.Find() == nil
	})
	return conptySupported
}

// DefaultShell returns the preferred interactive shell on the local Windows host.
func DefaultShell() string {
	for _, candidate := range []string{"pwsh.exe", "powershell.exe"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		if info, err := os.Stat(comspec); err == nil && !info.IsDir() {
			return comspec
		}
	}
	if path, err := exec.LookPath("cmd.exe"); err == nil {
		return path
	}
	return "cmd.exe"
}

// Open spawns an interactive local shell attached to a Windows ConPTY.
func Open(ctx context.Context, rows, cols int) (terminals.Shell, error) {
	shell := DefaultShell()
	return OpenCommand(ctx, shell, windowsShellArgs(shell), rows, cols)
}

// OpenCommand spawns the given command attached to a new Windows ConPTY.
func OpenCommand(ctx context.Context, name string, args []string, rows, cols int) (terminals.Shell, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !Supported() {
		return nil, fault.New(501, "local_terminal_unsupported", "当前 Windows 版本不支持 ConPTY（需要 Windows 10 1809 及以上版本）。")
	}
	resolved, err := resolveWindowsExecutable(name)
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法找到本地终端程序："+err.Error())
	}

	var ptyInRead, ptyInWrite, ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法创建本地终端输入管道："+err.Error())
	}
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		return nil, fault.New(500, "local_pty_failed", "无法创建本地终端输出管道："+err.Error())
	}

	closeHandle := func(h *windows.Handle) {
		if *h != 0 {
			_ = windows.CloseHandle(*h)
			*h = 0
		}
	}
	var hpc windows.Handle
	var job windows.Handle
	succeeded := false
	defer func() {
		if succeeded {
			return
		}
		closeHandle(&ptyInRead)
		closeHandle(&ptyInWrite)
		closeHandle(&ptyOutRead)
		closeHandle(&ptyOutWrite)
		if hpc != 0 {
			windows.ClosePseudoConsole(hpc)
			hpc = 0
		}
		closeHandle(&job)
	}()

	x, y := clampConPTYCoord(rows, cols)
	if err := windows.CreatePseudoConsole(windows.Coord{X: x, Y: y}, ptyInRead, ptyOutWrite, 0, &hpc); err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法初始化 Windows ConPTY："+err.Error())
	}
	// ConPTY duplicates the pipe ends it owns into conhost.exe. Closing our
	// copies ensures ClosePseudoConsole cleanly delivers EOF on ptyOutRead.
	closeHandle(&ptyInRead)
	closeHandle(&ptyOutWrite)

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法初始化进程属性列表："+err.Error())
	}
	defer attrList.Delete()
	if err := updatePseudoConsoleAttribute(attrList.List(), hpc); err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法绑定 ConPTY 到子进程："+err.Error())
	}

	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	// Setting STARTF_USESTDHANDLES with zero handles prevents CreateProcess from
	// copying redirected parent stdin/stdout/stderr (such as the daemon log file
	// or NUL) into the child, ensuring standard handles bind to the ConPTY.
	siEx.Flags = windows.STARTF_USESTDHANDLES
	siEx.ProcThreadAttributeList = attrList.List()

	cmdArgs := make([]string, 0, 1+len(args))
	cmdArgs = append(cmdArgs, resolved)
	cmdArgs = append(cmdArgs, args...)
	cmdLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmdArgs))
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法构造启动命令："+err.Error())
	}
	appName, err := windows.UTF16PtrFromString(resolved)
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法解析终端程序路径："+err.Error())
	}
	envBlock, err := encodeWindowsEnvBlock(buildLocalEnv(os.Environ(), true))
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法构造终端环境变量："+err.Error())
	}

	var dirPtr *uint16
	if home, homeErr := os.UserHomeDir(); homeErr == nil && home != "" {
		if info, statErr := os.Stat(home); statErr == nil && info.IsDir() {
			if ptr, convErr := windows.UTF16PtrFromString(home); convErr == nil {
				dirPtr = ptr
			}
		}
	}

	job = createKillOnCloseJob()
	creationFlags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if job != 0 {
		creationFlags |= windows.CREATE_SUSPENDED
	}
	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		appName,
		cmdLine,
		nil,
		nil,
		false,
		creationFlags,
		&envBlock[0],
		dirPtr,
		&siEx.StartupInfo,
		&pi,
	)
	runtime.KeepAlive(attrList)
	runtime.KeepAlive(&siEx)
	runtime.KeepAlive(envBlock)
	if err != nil {
		return nil, fault.New(500, "local_pty_failed", "无法启动本地终端："+err.Error())
	}
	if job != 0 {
		if assignErr := windows.AssignProcessToJobObject(job, pi.Process); assignErr != nil {
			closeHandle(&job)
		}
		if _, resumeErr := windows.ResumeThread(pi.Thread); resumeErr != nil {
			_ = windows.TerminateProcess(pi.Process, 1)
			_ = windows.CloseHandle(pi.Thread)
			_ = windows.CloseHandle(pi.Process)
			return nil, fault.New(500, "local_pty_failed", "无法恢复本地终端主线程："+resumeErr.Error())
		}
	}
	_ = windows.CloseHandle(pi.Thread)

	inFile := os.NewFile(uintptr(ptyInWrite), "conpty-in")
	outFile := os.NewFile(uintptr(ptyOutRead), "conpty-out")
	shell := &windowsShell{
		hpc:        hpc,
		procHandle: pi.Process,
		job:        job,
		inFile:     inFile,
		outFile:    outFile,
		outHandle:  ptyOutRead,
		done:       make(chan struct{}),
	}
	succeeded = true

	// Reap the child process unconditionally in a dedicated goroutine so an
	// early cancellation or Close() before Wait() never leaks process handles.
	go func() {
		_, waitErr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		var code uint32
		var codeErr error
		shell.procMu.Lock()
		if shell.procHandle != 0 {
			codeErr = windows.GetExitCodeProcess(shell.procHandle, &code)
			_ = windows.CloseHandle(shell.procHandle)
			shell.procHandle = 0
		}
		shell.procMu.Unlock()
		shell.exit = exitOfWindows(waitErr, codeErr, code)
		close(shell.done)
		// Flush remaining ConPTY output and signal EOF to stdout readers.
		go shell.closeConsole()
		time.AfterFunc(150*time.Millisecond, func() { _ = shell.closeInput() })
	}()

	if err := ctx.Err(); err != nil {
		_ = shell.Close()
		return nil, err
	}
	return shell, nil
}

// updatePseudoConsoleAttribute passes HPCON by value as lpValue (required by
// Win32 PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE) without storing a raw handle in
// any Go pointer slice.
func updatePseudoConsoleAttribute(attrList *windows.ProcThreadAttributeList, hpc windows.Handle) error {
	r1, _, callErr := procUpdateProcThreadAttribute.Call(
		uintptr(unsafe.Pointer(attrList)),
		0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
		uintptr(hpc),
		unsafe.Sizeof(hpc),
		0,
		0,
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return windows.ERROR_GEN_FAILURE
	}
	return nil
}

func createKillOnCloseJob() windows.Handle {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0
	}
	return job
}

func resolveWindowsExecutable(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("empty command")
	}
	if filepath.IsAbs(trimmed) || strings.ContainsAny(trimmed, `/\`) {
		return trimmed, nil
	}
	return exec.LookPath(trimmed)
}

type windowsShell struct {
	consoleMu  sync.Mutex
	hpc        windows.Handle
	procMu     sync.Mutex
	procHandle windows.Handle
	job        windows.Handle
	inFile     *os.File
	outFile    *os.File
	outHandle  windows.Handle
	done       chan struct{}
	exit       terminals.Exit
	inOnce     sync.Once
	pipeOnce   sync.Once
	closeOnce  sync.Once
}

func (shell *windowsShell) Stdout() io.Reader                { return shell.outFile }
func (shell *windowsShell) Stderr() io.Reader                { return eofReader{} }
func (shell *windowsShell) Input() io.Writer                 { return shell.inFile }
func (shell *windowsShell) Transport() connections.Transport { return nil }

func (shell *windowsShell) Resize(rows, cols int) error {
	shell.consoleMu.Lock()
	defer shell.consoleMu.Unlock()
	if shell.hpc == 0 {
		return io.ErrClosedPipe
	}
	x, y := clampConPTYCoord(rows, cols)
	return windows.ResizePseudoConsole(shell.hpc, windows.Coord{X: x, Y: y})
}

func (shell *windowsShell) Wait() terminals.Exit {
	<-shell.done
	return shell.exit
}

func (shell *windowsShell) closeInput() error {
	var err error
	shell.inOnce.Do(func() {
		err = shell.inFile.Close()
	})
	return err
}

func (shell *windowsShell) closePipes() error {
	var err error
	shell.pipeOnce.Do(func() {
		// Unblock any synchronous ReadFile waiting on outHandle and break the
		// pipe before ClosePseudoConsole so conhost cannot deadlock flushing.
		_ = windows.CancelIoEx(shell.outHandle, nil)
		outErr := shell.outFile.Close()
		inErr := shell.closeInput()
		if outErr != nil {
			err = outErr
		} else {
			err = inErr
		}
	})
	return err
}

func (shell *windowsShell) closeConsole() {
	shell.consoleMu.Lock()
	defer shell.consoleMu.Unlock()
	if shell.hpc != 0 {
		windows.ClosePseudoConsole(shell.hpc)
		shell.hpc = 0
	}
}

func (shell *windowsShell) forceTerminate() {
	shell.procMu.Lock()
	defer shell.procMu.Unlock()
	if shell.job != 0 {
		_ = windows.TerminateJobObject(shell.job, 1)
	}
	if shell.procHandle != 0 {
		_ = windows.TerminateProcess(shell.procHandle, 1)
	}
}

func (shell *windowsShell) closeJob() {
	shell.procMu.Lock()
	defer shell.procMu.Unlock()
	if shell.job != 0 {
		_ = windows.CloseHandle(shell.job)
		shell.job = 0
	}
}

func (shell *windowsShell) Close() error {
	var err error
	shell.closeOnce.Do(func() {
		err = shell.closePipes()
		shell.closeConsole()
		timer := time.NewTimer(300 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-shell.done:
		case <-timer.C:
			select {
			case <-shell.done:
			default:
				shell.forceTerminate()
				killTimer := time.NewTimer(2 * time.Second)
				defer killTimer.Stop()
				select {
				case <-shell.done:
				case <-killTimer.C:
				}
			}
		}
		shell.closeJob()
	})
	return err
}

func exitOfWindows(waitErr, codeErr error, code uint32) terminals.Exit {
	if waitErr != nil || codeErr != nil {
		return terminals.Exit{Disconnected: true}
	}
	exitCode := int(int32(code))
	return terminals.Exit{Code: &exitCode}
}
