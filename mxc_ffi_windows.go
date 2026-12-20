package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mxcRequiredExports is pinned to MXC 1.3.0. The release has no C header, so
// these names and the structs below are the ABI contract this cut accepts.
var mxcRequiredExports = []string{
	"mxc_version",
	"mxc_available_backends_json",
	"mxc_probe_request_json_with_error",
	"mxc_spawn_json",
	"mxc_sandbox_take_stdin",
	"mxc_sandbox_take_stdout",
	"mxc_sandbox_take_stderr",
	"mxc_stream_read",
	"mxc_stream_write",
	"mxc_stream_flush",
	"mxc_sandbox_try_wait_with_error",
	"mxc_sandbox_kill",
	"mxc_sandbox_free",
	"mxc_read_stream_free",
	"mxc_write_stream_free",
	"mxc_string_free",
	"mxc_error_detail_free",
}

// mxcOptionalExports are required only by shell capture diagnostics. The basic
// -exec cmd.exe path must continue to work when they are absent.
var mxcOptionalExports = []string{
	"mxc_spawn_extended_json",
	"mxc_sandbox_wait_with_error",
	"mxc_sandbox_output_metadata_json",
	"mxc_sandbox_warnings_json",
}

// mxcErrorDetail mirrors MxcErrorDetail (five NUL-terminated UTF-8 pointers).
type mxcErrorDetail struct {
	message     *byte
	operation   *byte
	nativeCode  *byte
	remediation *byte
	detailsJSON *byte
}

type mxcModule interface {
	Proc(name string) (uintptr, error)
}

type mxcWindowsModule struct {
	handle windows.Handle
}

func (m *mxcWindowsModule) Proc(name string) (uintptr, error) {
	return windows.GetProcAddress(m.handle, name)
}

func loadMXCWindowsModule(path string) (mxcModule, error) {
	flags := uintptr(windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	h, err := windows.LoadLibraryEx(path, 0, flags)
	if err != nil {
		return nil, err
	}
	// The module is deliberately kept loaded for the process lifetime: its
	// sandbox handles and the proc addresses taken from it stay live.
	return &mxcWindowsModule{handle: h}, nil
}

type mxcLoadDeps struct {
	executable      func() (string, error)
	systemDirectory func() (string, error)
	exists          func(string) (bool, error)
	load            func(string) (mxcModule, error)
	newLibrary      func(string, mxcModule) (*mxcLibrary, error)
}

func defaultMXCLoadDeps() mxcLoadDeps {
	return mxcLoadDeps{
		executable:      os.Executable,
		systemDirectory: windows.GetSystemDirectory,
		exists:          mxcFileExists,
		load:            loadMXCWindowsModule,
		newLibrary:      newMXCLibrary,
	}
}

func mxcFileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func mxcDLLCandidates(deps mxcLoadDeps) (appLocal, system32 string, err error) {
	exe, err := deps.executable()
	if err != nil {
		return "", "", fmt.Errorf("find sbxshell executable: %w", err)
	}
	sysDir, err := deps.systemDirectory()
	if err != nil {
		return "", "", fmt.Errorf("find Windows system directory: %w", err)
	}
	appLocal = filepath.Join(filepath.Dir(exe), mxcDLLName)
	system32 = filepath.Join(sysDir, mxcDLLName)
	return appLocal, system32, nil
}

func resolveMXCDLLPath(deps mxcLoadDeps) (selected, other string, appLocalSelected bool, err error) {
	appLocal, system32, err := mxcDLLCandidates(deps)
	if err != nil {
		return "", "", false, err
	}
	appExists, err := deps.exists(appLocal)
	if err != nil {
		return "", "", false, fmt.Errorf("check MXC DLL %s: %w", appLocal, err)
	}
	if appExists {
		return appLocal, system32, true, nil
	}
	sysExists, err := deps.exists(system32)
	if err != nil {
		return "", "", false, fmt.Errorf("check MXC DLL %s: %w", system32, err)
	}
	if sysExists {
		return system32, appLocal, false, nil
	}
	return "", "", false, fmt.Errorf("%s was not found; checked the app-local path %s and the native System32 path %s", mxcDLLName, appLocal, system32)
}

func loadMXCLibrary() (*mxcLibrary, error) {
	return loadMXCLibraryWithDeps(defaultMXCLoadDeps())
}

func loadMXCLibraryWithDeps(deps mxcLoadDeps) (*mxcLibrary, error) {
	selected, other, appLocal, err := resolveMXCDLLPath(deps)
	if err != nil {
		return nil, err
	}
	mod, err := deps.load(selected)
	if err != nil {
		if appLocal {
			return nil, fmt.Errorf("load MXC DLL %s failed (the app-local file exists, so %s is not tried): %w", selected, other, err)
		}
		return nil, fmt.Errorf("load MXC DLL %s failed (the app-local candidate %s was absent): %w", selected, other, err)
	}
	lib, err := deps.newLibrary(selected, mod)
	if err != nil {
		if appLocal {
			return nil, fmt.Errorf("inspect MXC DLL %s failed (the app-local file exists, so %s is not tried): %w", selected, other, err)
		}
		return nil, fmt.Errorf("inspect MXC DLL %s failed (the app-local candidate %s was absent): %w", selected, other, err)
	}
	if err := lib.checkVersionAndBackends(); err != nil {
		if appLocal {
			return nil, fmt.Errorf("MXC DLL %s is not the supported runtime (the app-local file exists, so %s is not tried): %w", selected, other, err)
		}
		return nil, fmt.Errorf("MXC DLL %s is not the supported runtime (the app-local candidate %s was absent): %w", selected, other, err)
	}
	return lib, nil
}

type mxcLibrary struct {
	path       string
	module     mxcModule
	procs      map[string]uintptr
	version    string
	versionFn  func() (string, error)
	backendsFn func() (string, error)
}

func newMXCLibrary(path string, mod mxcModule) (*mxcLibrary, error) {
	lib := &mxcLibrary{
		path:   path,
		module: mod,
		procs:  make(map[string]uintptr, len(mxcRequiredExports)),
	}
	for _, name := range mxcRequiredExports {
		proc, err := mod.Proc(name)
		if err != nil {
			return nil, fmt.Errorf("resolve MXC export %s: %w", name, err)
		}
		if proc == 0 {
			return nil, fmt.Errorf("resolve MXC export %s: null address", name)
		}
		lib.procs[name] = proc
	}
	for _, name := range mxcOptionalExports {
		proc, err := mod.Proc(name)
		if err == nil && proc != 0 {
			lib.procs[name] = proc
		}
	}
	lib.versionFn = lib.readVersion
	lib.backendsFn = lib.readAvailableBackends
	return lib, nil
}

func (l *mxcLibrary) Path() string    { return l.path }
func (l *mxcLibrary) Version() string { return l.version }

// SupportsExtendedSpawn reports whether the loaded DLL exposes
// mxc_spawn_extended_json, which the interactive shell needs to hand its
// worker inherited pipes.
func (l *mxcLibrary) SupportsExtendedSpawn() bool {
	_, ok := l.procs["mxc_spawn_extended_json"]
	return ok
}

// SupportsCaptureMetadata reports whether the loaded DLL exposes the extended
// spawn, terminal wait, and output metadata/warnings getters required by
// capture diagnostics. Capture is refused without them.
func (l *mxcLibrary) SupportsCaptureMetadata() bool {
	for _, name := range mxcOptionalExports {
		if _, ok := l.procs[name]; !ok {
			return false
		}
	}
	return true
}

func (l *mxcLibrary) checkVersionAndBackends() error {
	version, err := l.versionFn()
	if err != nil {
		return fmt.Errorf("read mxc_version: %w", err)
	}
	if version != mxcSupportedVersion {
		return fmt.Errorf("mxc_version = %q, want exactly %q", version, mxcSupportedVersion)
	}
	backends, err := l.backendsFn()
	if err != nil {
		return fmt.Errorf("read mxc_available_backends_json: %w", err)
	}
	ok, err := mxcHasProcessContainer(backends)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("MXC available backends %s do not include %q", backends, "processcontainer")
	}
	l.version = version
	return nil
}

func mxcHasProcessContainer(data string) (bool, error) {
	var entries []struct {
		Backend string `json:"backend"`
	}
	if err := json.Unmarshal([]byte(data), &entries); err != nil {
		return false, fmt.Errorf("parse MXC available backends: %w", err)
	}
	for _, entry := range entries {
		if entry.Backend == "processcontainer" {
			return true, nil
		}
	}
	return false, nil
}

func (l *mxcLibrary) call(name string, args ...uintptr) (uintptr, error) {
	proc, ok := l.procs[name]
	if !ok {
		return 0, fmt.Errorf("MXC export %s was not resolved", name)
	}
	r1, _, _ := syscall.SyscallN(proc, args...)
	return r1, nil
}

// mxcReadCString reads a NUL-terminated UTF-8 string at an address returned by
// the FFI. Reading it through ReadProcessMemory avoids turning that raw uintptr
// into an unsafe.Pointer in Go; the bytes belong to the DLL, not to the Go heap.
func mxcReadCString(addr uintptr) (string, error) {
	if addr == 0 {
		return "", fmt.Errorf("null C string")
	}
	cur := addr
	var out []byte
	for {
		var mbi windows.MemoryBasicInformation
		if err := windows.VirtualQuery(cur, &mbi, unsafe.Sizeof(mbi)); err != nil {
			return "", fmt.Errorf("VirtualQuery at 0x%x: %w", cur, err)
		}
		end := mbi.BaseAddress + mbi.RegionSize
		if cur < mbi.BaseAddress || cur >= end {
			return "", fmt.Errorf("VirtualQuery at 0x%x returned an unusable region", cur)
		}
		size := end - cur
		if size > 4096 {
			size = 4096
		}
		buf := make([]byte, size)
		var read uintptr
		if err := windows.ReadProcessMemory(windows.CurrentProcess(), cur, &buf[0], size, &read); err != nil {
			return "", fmt.Errorf("ReadProcessMemory at 0x%x: %w", cur, err)
		}
		if read == 0 {
			return "", fmt.Errorf("ReadProcessMemory at 0x%x read no bytes", cur)
		}
		if i := bytes.IndexByte(buf[:read], 0); i >= 0 {
			out = append(out, buf[:i]...)
			return string(out), nil
		}
		out = append(out, buf[:read]...)
		if read < size {
			return "", fmt.Errorf("C string at 0x%x is not terminated", addr)
		}
		cur += read
	}
}

func (l *mxcLibrary) readVersion() (string, error) {
	r1, err := l.call("mxc_version")
	if err != nil {
		return "", err
	}
	if r1 == 0 {
		return "", fmt.Errorf("mxc_version returned null")
	}
	return mxcReadCString(r1)
}

func (l *mxcLibrary) readAvailableBackends() (string, error) {
	r1, err := l.call("mxc_available_backends_json")
	if err != nil {
		return "", err
	}
	if r1 == 0 {
		return "", fmt.Errorf("mxc_available_backends_json returned null")
	}
	s, readErr := mxcReadCString(r1)
	l.freeString(r1)
	if readErr != nil {
		return "", readErr
	}
	return s, nil
}

func (l *mxcLibrary) freeString(p uintptr) {
	if p == 0 {
		return
	}
	_, _ = l.call("mxc_string_free", p)
}

func (l *mxcLibrary) freeErrorDetail(d *mxcErrorDetail) {
	if d == nil {
		return
	}
	_, _ = l.call("mxc_error_detail_free", uintptr(unsafe.Pointer(d)))
}

func mxcDetailString(d *mxcErrorDetail) string {
	fields := []struct {
		name string
		p    *byte
	}{
		{"", d.message},
		{"operation", d.operation},
		{"native", d.nativeCode},
		{"remediation", d.remediation},
		{"details", d.detailsJSON},
	}
	var parts []string
	for _, field := range fields {
		value := windows.BytePtrToString(field.p)
		if value == "" {
			continue
		}
		if field.name == "" {
			parts = append(parts, value)
		} else {
			parts = append(parts, field.name+"="+value)
		}
	}
	return strings.Join(parts, "; ")
}

func mxcDetailError(operation string, status uintptr, d *mxcErrorDetail) error {
	if detail := mxcDetailString(d); detail != "" {
		return fmt.Errorf("%s failed with MXC status %d: %s", operation, status, detail)
	}
	return fmt.Errorf("%s failed with MXC status %d", operation, status)
}

func (l *mxcLibrary) Probe(request []byte) (string, error) {
	cstr, err := syscall.BytePtrFromString(string(request))
	if err != nil {
		return "", fmt.Errorf("encode MXC probe request: %w", err)
	}
	var out *byte
	var detail mxcErrorDetail
	status, err := l.call("mxc_probe_request_json_with_error",
		uintptr(unsafe.Pointer(cstr)),
		uintptr(unsafe.Pointer(&out)),
		uintptr(unsafe.Pointer(&detail)),
	)
	runtime.KeepAlive(cstr)
	runtime.KeepAlive(request)
	if err != nil {
		return "", err
	}
	if status != 0 {
		err := mxcDetailError("mxc_probe_request_json_with_error", status, &detail)
		l.freeErrorDetail(&detail)
		return "", err
	}
	if out == nil {
		l.freeErrorDetail(&detail)
		return "", fmt.Errorf("mxc_probe_request_json_with_error succeeded but returned no JSON")
	}
	result, readErr := mxcReadCString(uintptr(unsafe.Pointer(out)))
	l.freeString(uintptr(unsafe.Pointer(out)))
	l.freeErrorDetail(&detail)
	if readErr != nil {
		return "", fmt.Errorf("read MXC probe result: %w", readErr)
	}
	return result, nil
}

func (l *mxcLibrary) Spawn(request []byte) (mxcChild, error) {
	cstr, err := syscall.BytePtrFromString(string(request))
	if err != nil {
		return nil, fmt.Errorf("encode MXC spawn request: %w", err)
	}
	var handle uintptr
	var detail mxcErrorDetail
	status, err := l.call("mxc_spawn_json",
		uintptr(unsafe.Pointer(cstr)),
		0,
		uintptr(unsafe.Pointer(&handle)),
		uintptr(unsafe.Pointer(&detail)),
	)
	runtime.KeepAlive(cstr)
	runtime.KeepAlive(request)
	if err != nil {
		return nil, err
	}
	if status != 0 {
		err := mxcDetailError("mxc_spawn_json", status, &detail)
		l.freeErrorDetail(&detail)
		return nil, err
	}
	if handle == 0 {
		l.freeErrorDetail(&detail)
		return nil, fmt.Errorf("mxc_spawn_json succeeded but returned no sandbox handle")
	}
	l.freeErrorDetail(&detail)
	return &mxcSandbox{lib: l, handle: handle}, nil
}

// SpawnExtended starts a sandbox through mxc_spawn_extended_json and selects
// its stdio mode. The basic spawn path stays on mxc_spawn_json.
func (l *mxcLibrary) SpawnExtended(request []byte, stdio uint32) (mxcChild, error) {
	if _, ok := l.procs["mxc_spawn_extended_json"]; !ok {
		return nil, fmt.Errorf("MXC export mxc_spawn_extended_json is not available in this runtime")
	}
	cstr, err := syscall.BytePtrFromString(string(request))
	if err != nil {
		return nil, fmt.Errorf("encode MXC spawn request: %w", err)
	}
	var handle uintptr
	var detail mxcErrorDetail
	status, err := l.call("mxc_spawn_extended_json",
		uintptr(unsafe.Pointer(cstr)),
		0,
		uintptr(stdio),
		uintptr(unsafe.Pointer(&handle)),
		uintptr(unsafe.Pointer(&detail)),
	)
	runtime.KeepAlive(cstr)
	runtime.KeepAlive(request)
	if err != nil {
		return nil, err
	}
	if status != 0 {
		err := mxcDetailError("mxc_spawn_extended_json", status, &detail)
		l.freeErrorDetail(&detail)
		return nil, err
	}
	if handle == 0 {
		l.freeErrorDetail(&detail)
		return nil, fmt.Errorf("mxc_spawn_extended_json succeeded but returned no sandbox handle")
	}
	l.freeErrorDetail(&detail)
	return &mxcSandbox{lib: l, handle: handle}, nil
}

type mxcSandbox struct {
	lib    *mxcLibrary
	handle uintptr
}

func (s *mxcSandbox) TakeStdin() (mxcWriteStream, error) {
	r1, err := s.lib.call("mxc_sandbox_take_stdin", s.handle)
	if err != nil {
		return nil, err
	}
	if r1 == 0 {
		return nil, fmt.Errorf("mxc_sandbox_take_stdin returned null")
	}
	return &mxcWriteStreamHandle{lib: s.lib, handle: r1}, nil
}

func (s *mxcSandbox) TakeStdout() (mxcReadStream, error) {
	r1, err := s.lib.call("mxc_sandbox_take_stdout", s.handle)
	if err != nil {
		return nil, err
	}
	if r1 == 0 {
		return nil, fmt.Errorf("mxc_sandbox_take_stdout returned null")
	}
	return &mxcReadStreamHandle{lib: s.lib, handle: r1}, nil
}

func (s *mxcSandbox) TakeStderr() (mxcReadStream, error) {
	r1, err := s.lib.call("mxc_sandbox_take_stderr", s.handle)
	if err != nil {
		return nil, err
	}
	if r1 == 0 {
		return nil, fmt.Errorf("mxc_sandbox_take_stderr returned null")
	}
	return &mxcReadStreamHandle{lib: s.lib, handle: r1}, nil
}

func (s *mxcSandbox) TryWait() (exit int32, running, timedOut bool, err error) {
	var outExit, outRunning, outTimedOut int32
	var detail mxcErrorDetail
	status, callErr := s.lib.call("mxc_sandbox_try_wait_with_error",
		s.handle,
		uintptr(unsafe.Pointer(&outExit)),
		uintptr(unsafe.Pointer(&outRunning)),
		uintptr(unsafe.Pointer(&outTimedOut)),
		uintptr(unsafe.Pointer(&detail)),
	)
	if callErr != nil {
		return 0, false, false, callErr
	}
	if status != 0 {
		err := mxcDetailError("mxc_sandbox_try_wait_with_error", status, &detail)
		s.lib.freeErrorDetail(&detail)
		return 0, false, false, err
	}
	s.lib.freeErrorDetail(&detail)
	return outExit, outRunning != 0, outTimedOut != 0, nil
}

// WaitTerminal performs the blocking terminal wait. The non-blocking TryWait
// poll only observes the process; a terminal wait is what finalizes structured
// output such as captureDenials metadata.
func (s *mxcSandbox) WaitTerminal() (int32, bool, error) {
	var outExit, outTimedOut int32
	var detail mxcErrorDetail
	status, callErr := s.lib.call("mxc_sandbox_wait_with_error",
		s.handle,
		uintptr(unsafe.Pointer(&outExit)),
		uintptr(unsafe.Pointer(&outTimedOut)),
		uintptr(unsafe.Pointer(&detail)),
	)
	if callErr != nil {
		return 0, false, callErr
	}
	if status != 0 {
		err := mxcDetailError("mxc_sandbox_wait_with_error", status, &detail)
		s.lib.freeErrorDetail(&detail)
		return 0, false, err
	}
	s.lib.freeErrorDetail(&detail)
	return outExit, outTimedOut != 0, nil
}

func (s *mxcSandbox) Kill() error {
	if s.handle == 0 {
		return fmt.Errorf("MXC sandbox handle is already freed")
	}
	status, err := s.lib.call("mxc_sandbox_kill", s.handle)
	if err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("mxc_sandbox_kill failed with MXC status %d", status)
	}
	return nil
}

// OutputMetadata returns the JSON document the DLL produced for the completed
// sandbox. It must be called before Free. An empty string with a nil error
// means the runtime reported no metadata.
func (s *mxcSandbox) OutputMetadata() (string, error) {
	return s.readJSONExport("mxc_sandbox_output_metadata_json")
}

// Warnings returns the JSON warnings document for the completed sandbox. It
// must be called before Free. An empty string with a nil error means the
// runtime reported no warnings.
func (s *mxcSandbox) Warnings() (string, error) {
	return s.readJSONExport("mxc_sandbox_warnings_json")
}

func (s *mxcSandbox) readJSONExport(name string) (string, error) {
	if s.handle == 0 {
		return "", fmt.Errorf("MXC sandbox handle is already freed")
	}
	if _, ok := s.lib.procs[name]; !ok {
		return "", fmt.Errorf("MXC export %s is not available in this runtime", name)
	}
	var out *byte
	status, err := s.lib.call(name, s.handle, uintptr(unsafe.Pointer(&out)))
	if err != nil {
		return "", err
	}
	if status != 0 {
		return "", fmt.Errorf("%s failed with MXC status %d", name, status)
	}
	if out == nil {
		// A successful status with a null pointer means the runtime had no
		// document to return (for example, no warnings). Treat that as an
		// empty document, not as an error.
		return "", nil
	}
	result, readErr := mxcReadCString(uintptr(unsafe.Pointer(out)))
	s.lib.freeString(uintptr(unsafe.Pointer(out)))
	if readErr != nil {
		return "", fmt.Errorf("read %s result: %w", name, readErr)
	}
	return result, nil
}

func (s *mxcSandbox) Free() error {
	if s.handle == 0 {
		return nil
	}
	h := s.handle
	s.handle = 0
	_, _ = s.lib.call("mxc_sandbox_free", h)
	return nil
}

type mxcReadStreamHandle struct {
	lib    *mxcLibrary
	handle uintptr
}

func (s *mxcReadStreamHandle) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.handle == 0 {
		return 0, io.EOF
	}
	var outRead uintptr
	status, err := s.lib.call("mxc_stream_read",
		s.handle,
		uintptr(unsafe.Pointer(&p[0])),
		uintptr(len(p)),
		uintptr(unsafe.Pointer(&outRead)),
	)
	if err != nil {
		return 0, err
	}
	if status != 0 {
		return 0, fmt.Errorf("mxc_stream_read failed with MXC status %d", status)
	}
	if outRead == 0 {
		return 0, io.EOF
	}
	if outRead > uintptr(len(p)) {
		return 0, fmt.Errorf("mxc_stream_read reported %d bytes for a %d-byte buffer", outRead, len(p))
	}
	return int(outRead), nil
}

func (s *mxcReadStreamHandle) Free() error {
	if s.handle == 0 {
		return nil
	}
	h := s.handle
	s.handle = 0
	_, _ = s.lib.call("mxc_read_stream_free", h)
	return nil
}

type mxcWriteStreamHandle struct {
	lib    *mxcLibrary
	handle uintptr
}

func (s *mxcWriteStreamHandle) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.handle == 0 {
		return 0, io.ErrClosedPipe
	}
	var outWritten uintptr
	status, err := s.lib.call("mxc_stream_write",
		s.handle,
		uintptr(unsafe.Pointer(&p[0])),
		uintptr(len(p)),
		uintptr(unsafe.Pointer(&outWritten)),
	)
	if err != nil {
		return 0, err
	}
	if status != 0 {
		return 0, fmt.Errorf("mxc_stream_write failed with MXC status %d", status)
	}
	if outWritten > uintptr(len(p)) {
		return 0, fmt.Errorf("mxc_stream_write reported %d bytes for a %d-byte buffer", outWritten, len(p))
	}
	return int(outWritten), nil
}

func (s *mxcWriteStreamHandle) Flush() error {
	if s.handle == 0 {
		return io.ErrClosedPipe
	}
	status, err := s.lib.call("mxc_stream_flush", s.handle)
	if err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("mxc_stream_flush failed with MXC status %d", status)
	}
	return nil
}

func (s *mxcWriteStreamHandle) Free() error {
	if s.handle == 0 {
		return nil
	}
	h := s.handle
	s.handle = 0
	_, _ = s.lib.call("mxc_write_stream_free", h)
	return nil
}
