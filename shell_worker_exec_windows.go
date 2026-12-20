package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// shellWorkerRun is the result of one helper run. The helper result file is
// optional for state: the worker's framed state still decides whether the line
// succeeded, but the helper result carries cancellation and capture metadata.
type shellWorkerRun struct {
	exitCode    int
	interrupted bool
	result      *mxcInheritHelperResult
}

func (r *mxcShellRunner) runWorkerContainer(ctx context.Context, request []byte, dec io.Writer, meta *mxcExitMetadata) (shellWorkerRun, error) {
	if err := ctx.Err(); err != nil {
		return shellWorkerRun{}, err
	}
	if r.input == nil {
		return shellWorkerRun{}, fmt.Errorf("shell stdin relay is not configured")
	}
	if r.stdout == nil {
		r.stdout = io.Discard
	}

	reqFile, err := os.CreateTemp("", "sbxshell-mxc-request-*.json")
	if err != nil {
		return shellWorkerRun{}, fmt.Errorf("create shell helper request: %w", err)
	}
	requestPath := reqFile.Name()
	defer func() {
		if err := os.Remove(requestPath); err != nil && !errors.Is(err, os.ErrNotExist) && r.stderr != nil {
			fmt.Fprintf(r.stderr, "sbxshell: remove shell helper request: %v\r\n", err)
		}
	}()
	if _, err := reqFile.Write(request); err != nil {
		reqFile.Close()
		return shellWorkerRun{}, fmt.Errorf("write shell helper request: %w", err)
	}
	if err := reqFile.Close(); err != nil {
		return shellWorkerRun{}, fmt.Errorf("close shell helper request: %w", err)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		return shellWorkerRun{}, fmt.Errorf("create shell stdin pipe: %w", err)
	}
	defer inR.Close()
	defer inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		return shellWorkerRun{}, fmt.Errorf("create shell stdout pipe: %w", err)
	}
	defer outR.Close()
	defer outW.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		return shellWorkerRun{}, fmt.Errorf("create shell stderr pipe: %w", err)
	}
	defer errR.Close()
	defer errW.Close()

	// Only the three child handles may cross the process boundary. The host's
	// write end of stdin and its read ends of stdout/stderr stay private.
	for _, f := range []*os.File{inR, outW, errW} {
		if err := setFileInheritable(f, true); err != nil {
			return shellWorkerRun{}, err
		}
	}
	for _, f := range []*os.File{inW, outR, errR} {
		if err := setFileInheritable(f, false); err != nil {
			return shellWorkerRun{}, err
		}
	}

	needMetadata := "0"
	if meta != nil {
		needMetadata = "1"
	}
	cmd := exec.Command(r.worker, mxcInheritHelperFlag, requestPath, needMetadata)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = errW
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		return shellWorkerRun{}, fmt.Errorf("start shell helper: %w", err)
	}
	// The helper owns duplicate write handles now.
	_ = outW.Close()
	_ = errW.Close()
	_ = setFileInheritable(inR, false)

	relayErrCh := make(chan error, 2)
	var relayWG sync.WaitGroup
	relayWG.Add(2)
	go func() {
		defer relayWG.Done()
		if _, err := io.Copy(r.stdout, outR); err != nil {
			relayErrCh <- fmt.Errorf("shell worker stdout relay: %w", err)
		}
	}()
	go func() {
		defer relayWG.Done()
		if _, err := io.Copy(dec, errR); err != nil {
			relayErrCh <- fmt.Errorf("shell worker stderr relay: %w", err)
		}
	}()

	fwd := r.input.startForward(inW)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var (
		cmdWaitErr      error
		userInterrupted bool
		ctxErr          error
		relayErr        error
		forwardErr      error
		helperSignalErr error
	)
	interrupt := func() {
		if err := interruptShellHelper(cmd); err != nil && helperSignalErr == nil {
			helperSignalErr = err
		}
	}
waitLoop:
	for {
		select {
		case <-sigCh:
			userInterrupted = true
			interrupt()
		case <-ctx.Done():
			ctxErr = ctx.Err()
			interrupt()
		case err := <-relayErrCh:
			if err != nil && relayErr == nil {
				relayErr = err
				interrupt()
			}
		case err := <-fwd.errCh:
			if err != nil && forwardErr == nil {
				forwardErr = err
				interrupt()
			}
		case cmdWaitErr = <-waitCh:
			break waitLoop
		}
	}

	exitCode := 0
	var waitErr error
	if cmdWaitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(cmdWaitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			waitErr = cmdWaitErr
		}
	}

	var result *mxcInheritHelperResult
	var resultErr error
	body, readErr := os.ReadFile(requestPath)
	if readErr != nil {
		resultErr = fmt.Errorf("read shell helper result: %w", readErr)
	} else {
		var parsed mxcInheritHelperResult
		if err := json.Unmarshal(body, &parsed); err != nil {
			resultErr = fmt.Errorf("parse shell helper result: %w", err)
		} else if parsed.Version != mxcInheritHelperResultVersion {
			resultErr = fmt.Errorf("shell helper did not write a result")
		} else {
			result = &parsed
		}
	}
	if result != nil {
		result.applyMetadata(meta)
	}

	unwritten, fwdErr := fwd.stopAndTake()
	if forwardErr == nil && fwdErr != nil {
		forwardErr = fwdErr
	}
	unread, drainErr := drainShellInputPipe(inR)
	r.input.restore(unread, unwritten)
	_ = inR.Close()

	relayTimeoutErr := waitShellRelays(&relayWG, 5*time.Second, func() {
		_ = outR.Close()
		_ = errR.Close()
	})
	for {
		select {
		case err := <-relayErrCh:
			if err != nil && relayErr == nil {
				relayErr = err
			}
		default:
			goto relaysDrained
		}
	}
relaysDrained:
	if relayErr == nil && relayTimeoutErr != nil {
		relayErr = relayTimeoutErr
	}

	run := shellWorkerRun{exitCode: exitCode, interrupted: userInterrupted, result: result}
	switch {
	case waitErr != nil:
		return run, fmt.Errorf("wait for shell helper: %w", waitErr)
	case userInterrupted:
		return run, nil
	case ctxErr != nil:
		return run, ctxErr
	case forwardErr != nil:
		return run, fmt.Errorf("shell stdin relay: %w", forwardErr)
	case relayErr != nil:
		return run, relayErr
	case drainErr != nil:
		return run, fmt.Errorf("recover shell stdin: %w", drainErr)
	case resultErr != nil:
		return run, resultErr
	case result != nil && result.Error != "":
		return run, fmt.Errorf("shell worker helper: %s", result.Error)
	case result != nil && result.Cancelled:
		run.interrupted = true
		return run, nil
	case exitCode == mxcCancelledExitCode:
		run.interrupted = true
		return run, nil
	}
	if helperSignalErr != nil {
		return run, helperSignalErr
	}
	return run, nil
}

func setFileInheritable(f *os.File, inherit bool) error {
	var flags uint32
	if inherit {
		flags = windows.HANDLE_FLAG_INHERIT
	}
	if err := windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, flags); err != nil {
		return fmt.Errorf("set handle inheritance on %s: %w", f.Name(), err)
	}
	return nil
}

func interruptShellHelper(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return fmt.Errorf("shell helper process is not running")
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); err != nil {
		if killErr := cmd.Process.Kill(); killErr != nil {
			return fmt.Errorf("forward CTRL_BREAK to shell helper: %v; terminate shell helper: %w", err, killErr)
		}
		return fmt.Errorf("forward CTRL_BREAK to shell helper: %v; shell helper was terminated", err)
	}
	return nil
}

func waitShellRelays(wg *sync.WaitGroup, timeout time.Duration, closeFns func()) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		closeFns()
		<-done
		return fmt.Errorf("shell worker output did not close after the worker exited")
	}
}

var procPeekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// drainShellInputPipe reads bytes already sitting in the worker's stdin pipe.
// It is called only after the helper/worker have exited and the host has
// closed its write end, so no new bytes can arrive.
func drainShellInputPipe(f *os.File) ([]byte, error) {
	var out []byte
	buf := make([]byte, shellInputChunk)
	h := windows.Handle(f.Fd())
	for {
		var available uint32
		ok, _, callErr := procPeekNamedPipe.Call(
			uintptr(h),
			0,
			0,
			0,
			uintptr(unsafe.Pointer(&available)),
			0,
		)
		if ok == 0 {
			if errors.Is(callErr, windows.ERROR_BROKEN_PIPE) || errors.Is(callErr, windows.ERROR_PIPE_NOT_CONNECTED) {
				// Once the write end is closed, PeekNamedPipe reports a broken
				// pipe. Bytes written before the close can still be read, so
				// try a direct read before treating the pipe as empty.
				read, err := f.Read(buf)
				if read > 0 {
					out = append(out, buf[:read]...)
					continue
				}
				if err == nil || errors.Is(err, io.EOF) || errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
					return out, nil
				}
				return out, err
			}
			if callErr == nil {
				callErr = errors.New("unknown error")
			}
			return out, fmt.Errorf("PeekNamedPipe: %w", callErr)
		}
		if available == 0 {
			return out, nil
		}
		n := int(available)
		if n > len(buf) {
			n = len(buf)
		}
		read, err := f.Read(buf[:n])
		if read > 0 {
			out = append(out, buf[:read]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		if read == 0 {
			return out, nil
		}
	}
}
