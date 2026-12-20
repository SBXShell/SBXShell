package shell

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	errCommandNotFound = errors.New("command not found")
	errBatchFile       = errors.New("batch files are not run directly")
)

// resolveExternal resolves a command name to an executable image. A command
// with a path component is used as given; a bare name is searched in the
// current directory and then PATH. Only .exe and .com images are started
// automatically. A .bat/.cmd target is reported separately so the caller can
// point at cmd /c.
func resolveExternal(name, cwd string, env *envSet) (string, error) {
	if name == "" {
		return "", errCommandNotFound
	}
	if strings.IndexByte(name, 0) >= 0 {
		return "", fmt.Errorf("command contains NUL")
	}
	if strings.ContainsAny(name, `\/:`) {
		if filepath.VolumeName(name) != "" && !filepath.IsAbs(name) {
			return "", fmt.Errorf("drive-relative command %q is not supported; use a full path", name)
		}
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		return resolveInDir(p, true)
	}
	dirs := []string{cwd}
	if path, ok := env.get("PATH"); ok {
		for _, entry := range strings.Split(path, ";") {
			entry = strings.TrimSpace(entry)
			entry = strings.Trim(entry, `"`)
			if entry == "" {
				continue
			}
			if !filepath.IsAbs(entry) {
				entry = filepath.Join(cwd, entry)
			}
			dirs = append(dirs, filepath.Clean(entry))
		}
	}
	var firstErr error
	for _, dir := range dirs {
		p, err := resolveInDir(filepath.Join(dir, name), false)
		if err == nil {
			return p, nil
		}
		if errors.Is(err, errBatchFile) {
			return "", err
		}
		if !errors.Is(err, errCommandNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return "", firstErr
	}
	return "", errCommandNotFound
}

func resolveInDir(base string, explicit bool) (string, error) {
	ext := strings.ToLower(filepath.Ext(base))
	switch ext {
	case ".exe", ".com":
		ok, err := regularFile(base)
		if err != nil {
			return "", err
		}
		if ok {
			return base, nil
		}
		if explicit {
			return "", errCommandNotFound
		}
		return "", errCommandNotFound
	case ".bat", ".cmd":
		ok, err := regularFile(base)
		if err != nil {
			return "", err
		}
		if ok {
			return "", errBatchFile
		}
		return "", errCommandNotFound
	case "":
		for _, e := range []string{".exe", ".com"} {
			ok, err := regularFile(base + e)
			if err != nil {
				return "", err
			}
			if ok {
				return base + e, nil
			}
		}
		for _, e := range []string{".bat", ".cmd"} {
			ok, err := regularFile(base + e)
			if err != nil {
				return "", err
			}
			if ok {
				return "", errBatchFile
			}
		}
		return "", errCommandNotFound
	default:
		return "", errCommandNotFound
	}
}

func regularFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	return !info.IsDir(), nil
}

// runExternal starts one child with its own pipe handles and relays its
// stdout/stderr. It returns the child's exit code. A start failure is returned
// as an error with a zero code.
func runExternal(ioCtx cmdIO, image, cmdline, cwd string, env []string) (int, error) {
	if ioCtx.in == nil {
		ioCtx.in = eofReader{}
	}
	if ioCtx.out == nil {
		ioCtx.out = io.Discard
	}
	if ioCtx.err == nil {
		ioCtx.err = io.Discard
	}

	envBlock, err := makeEnvBlock(env)
	if err != nil {
		return 0, err
	}

	app, err := windows.UTF16PtrFromString(image)
	if err != nil {
		return 0, fmt.Errorf("encode image path: %w", err)
	}
	cmdPtr, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return 0, fmt.Errorf("encode command line: %w", err)
	}
	cwdPtr, err := windows.UTF16PtrFromString(cwd)
	if err != nil {
		return 0, fmt.Errorf("encode working directory: %w", err)
	}

	childIn, err := prepareChildInput(ioCtx.in)
	if err != nil {
		return 0, err
	}
	defer childIn.closeAll()
	outR, outW, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("create stdout pipe: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return 0, fmt.Errorf("create stderr pipe: %w", err)
	}
	childOut, err := duplicateInheritable(windows.Handle(outW.Fd()))
	if err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, err
	}
	childErr, err := duplicateInheritable(windows.Handle(errW.Fd()))
	if err != nil {
		windows.CloseHandle(childOut)
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, err
	}
	defer windows.CloseHandle(childOut)
	defer windows.CloseHandle(childErr)

	var si windows.StartupInfoEx
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = childIn.handle
	si.StdOutput = childOut
	si.StdErr = childErr

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer attrs.Delete()
	handles := []windows.Handle{childIn.handle, childOut, childErr}
	if err := attrs.Update(
		windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&handles[0]),
		uintptr(len(handles))*unsafe.Sizeof(handles[0]),
	); err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, fmt.Errorf("set handle list: %w", err)
	}
	si.ProcThreadAttributeList = attrs.List()

	job, _ := newShellJob()
	var pi windows.ProcessInformation
	startErr := windows.CreateProcess(
		app,
		cmdPtr,
		nil,
		nil,
		true,
		windows.CREATE_UNICODE_ENVIRONMENT|windows.EXTENDED_STARTUPINFO_PRESENT,
		&envBlock[0],
		cwdPtr,
		&si.StartupInfo,
		&pi,
	)
	if startErr != nil {
		if job != nil {
			job.Close()
		}
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, fmt.Errorf("CreateProcess: %w", startErr)
	}
	if job != nil {
		job.assign(pi.Process)
	}
	// The child has its own copies of these handles.
	childIn.start()
	childIn.closeHandle()
	outW.Close()
	errW.Close()
	windows.CloseHandle(pi.Thread)

	var outWG, errWG sync.WaitGroup
	outWG.Add(1)
	errWG.Add(1)
	go func() {
		defer outWG.Done()
		_, _ = io.Copy(ioCtx.out, outR)
	}()
	go func() {
		defer errWG.Done()
		_, _ = io.Copy(ioCtx.err, errR)
	}()

	_, waitErr := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
	if job != nil {
		// Kill any descendants that kept the pipes open.
		job.Close()
	}
	var code uint32
	getErr := windows.GetExitCodeProcess(pi.Process, &code)
	windows.CloseHandle(pi.Process)

	// A descendant that is not in a job (nested job assignment failed) could
	// hold a pipe open indefinitely. After the direct child exits, give the
	// relays a bounded drain window and then close the read ends.
	done := make(chan struct{})
	go func() {
		outWG.Wait()
		errWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(5 * time.Second)
	select {
	case <-done:
		timer.Stop()
		outR.Close()
		errR.Close()
	case <-timer.C:
		outR.Close()
		errR.Close()
		<-done
	}
	if waitErr != nil {
		return 0, fmt.Errorf("WaitForSingleObject: %w", waitErr)
	}
	if getErr != nil {
		return 0, fmt.Errorf("GetExitCodeProcess: %w", getErr)
	}
	return int(int32(code)), nil
}

type childInput struct {
	handle windows.Handle
	w      *os.File
	reader io.Reader
}

func (c *childInput) start() {
	if c == nil || c.w == nil {
		return
	}
	go func() {
		_, _ = io.Copy(c.w, c.reader)
		c.w.Close()
	}()
}

func (c *childInput) closeHandle() {
	if c == nil || c.handle == 0 {
		return
	}
	windows.CloseHandle(c.handle)
	c.handle = 0
}

func (c *childInput) closeAll() {
	if c == nil {
		return
	}
	c.closeHandle()
	if c.w != nil {
		c.w.Close()
		c.w = nil
	}
}

func prepareChildInput(in io.Reader) (*childInput, error) {
	if f, ok := in.(*os.File); ok {
		h, err := duplicateInheritable(windows.Handle(f.Fd()))
		if err != nil {
			return nil, err
		}
		return &childInput{handle: h}, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	child, err := duplicateInheritable(windows.Handle(r.Fd()))
	if err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	r.Close()
	return &childInput{handle: child, w: w, reader: in}, nil
}

func duplicateInheritable(h windows.Handle) (windows.Handle, error) {
	cur, err := windows.GetCurrentProcess()
	if err != nil {
		return 0, fmt.Errorf("GetCurrentProcess: %w", err)
	}
	var out windows.Handle
	if err := windows.DuplicateHandle(cur, h, cur, &out, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, fmt.Errorf("DuplicateHandle: %w", err)
	}
	return out, nil
}

func makeEnvBlock(entries []string) ([]uint16, error) {
	sorted := append([]string(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ni, _, _ := splitEnvEntry(sorted[i])
		nj, _, _ := splitEnvEntry(sorted[j])
		li := strings.ToLower(ni)
		lj := strings.ToLower(nj)
		if li != lj {
			return li < lj
		}
		return sorted[i] < sorted[j]
	})
	block := make([]uint16, 0, len(sorted)*16+2)
	for _, entry := range sorted {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, fmt.Errorf("environment entry contains NUL")
		}
		u, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, fmt.Errorf("encode environment block: %w", err)
		}
		block = append(block, u[:len(u)-1]...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}

type shellJob struct {
	handle windows.Handle
}

func newShellJob() (*shellJob, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &shellJob{handle: h}, nil
}

func (j *shellJob) assign(process windows.Handle) {
	if j == nil || j.handle == 0 {
		return
	}
	// Some environments forbid nested job assignment. The process is already
	// running, so a failure only weakens descendant cleanup, not confinement.
	_ = windows.AssignProcessToJobObject(j.handle, process)
}

func (j *shellJob) Close() {
	if j == nil || j.handle == 0 {
		return
	}
	windows.CloseHandle(j.handle)
	j.handle = 0
}
