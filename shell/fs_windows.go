package shell

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func resolvePath(cwd, target string) (string, error) {
	if target == "" {
		return cwd, nil
	}
	if filepath.VolumeName(target) != "" && !filepath.IsAbs(target) {
		return "", fmt.Errorf("drive-relative path %q is not supported; use a full path", target)
	}
	if filepath.VolumeName(target) == "" && strings.HasPrefix(target, `\`) && !strings.HasPrefix(target, `\\`) {
		target = filepath.VolumeName(cwd) + target
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(cwd, target)
	}
	return filepath.Clean(target), nil
}

func hasWildcard(s string) bool { return strings.ContainsAny(s, "*?") }

func matchName(pattern, name string) bool {
	ok, err := filepath.Match(strings.ToLower(pattern), strings.ToLower(name))
	return err == nil && ok
}

type attrFilter struct {
	set       bool
	require   uint32
	forbid    uint32
	dirsOnly  bool
	filesOnly bool
}

func defaultAttrFilter() attrFilter {
	return attrFilter{
		set:    true,
		forbid: windows.FILE_ATTRIBUTE_HIDDEN | windows.FILE_ATTRIBUTE_SYSTEM,
	}
}

func (f attrFilter) allow(e dirEntryInfo) bool {
	if f.dirsOnly && !e.isDir {
		return false
	}
	if f.filesOnly && e.isDir {
		return false
	}
	if e.attrs&f.forbid != 0 {
		return false
	}
	if f.require != 0 && e.attrs&f.require != f.require {
		return false
	}
	return true
}

func parseAttrFilter(spec string) (attrFilter, error) {
	f := attrFilter{set: true}
	for i := 0; i < len(spec); i++ {
		c := spec[i]
		neg := false
		if c == '-' {
			neg = true
			i++
			if i >= len(spec) {
				return f, fmt.Errorf("missing attribute after '-'")
			}
			c = spec[i]
		}
		switch strings.ToLower(string(c)) {
		case "d":
			if neg {
				f.filesOnly = true
			} else {
				f.dirsOnly = true
			}
		case "h":
			if neg {
				f.forbid |= windows.FILE_ATTRIBUTE_HIDDEN
			} else {
				f.require |= windows.FILE_ATTRIBUTE_HIDDEN
			}
		case "s":
			if neg {
				f.forbid |= windows.FILE_ATTRIBUTE_SYSTEM
			} else {
				f.require |= windows.FILE_ATTRIBUTE_SYSTEM
			}
		case "r":
			if neg {
				f.forbid |= windows.FILE_ATTRIBUTE_READONLY
			} else {
				f.require |= windows.FILE_ATTRIBUTE_READONLY
			}
		case "a":
			if neg {
				f.forbid |= windows.FILE_ATTRIBUTE_ARCHIVE
			} else {
				f.require |= windows.FILE_ATTRIBUTE_ARCHIVE
			}
		default:
			return f, fmt.Errorf("unknown attribute %q", string(c))
		}
	}
	return f, nil
}

type dirEntryInfo struct {
	name    string
	path    string
	isDir   bool
	size    int64
	mod     time.Time
	attrs   uint32
	reparse bool
}

func fileInfoEntry(name, path string, fi os.FileInfo) dirEntryInfo {
	e := dirEntryInfo{name: name, path: path, isDir: fi.IsDir(), size: fi.Size(), mod: fi.ModTime()}
	if data, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok && data != nil {
		e.attrs = data.FileAttributes
	}
	e.reparse = e.attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	return e
}

func listDirEntries(dir string, includeDots bool) ([]dirEntryInfo, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]dirEntryInfo, 0, len(des)+2)
	if includeDots {
		if di, err := os.Stat(dir); err == nil {
			out = append(out, fileInfoEntry(".", dir, di))
		}
		parent := filepath.Dir(dir)
		if pi, err := os.Stat(parent); err == nil {
			out = append(out, fileInfoEntry("..", parent, pi))
		} else if di, err := os.Stat(dir); err == nil {
			out = append(out, fileInfoEntry("..", parent, di))
		}
	}
	for _, de := range des {
		fi, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, fileInfoEntry(de.Name(), filepath.Join(dir, de.Name()), fi))
	}
	return out, nil
}

type dirOptions struct {
	bare       bool
	wide       bool
	lower      bool
	recurse    bool
	attr       *attrFilter
	sort       string
	patterns   []string
	totalFiles int
	totalBytes int64
	totalDirs  int
	summaryDir string
}

func dirBuiltin(s *session, args []string, ioCtx cmdIO) int {
	opts := &dirOptions{}
	for _, arg := range args {
		switch {
		case strings.EqualFold(arg, "/b"):
			opts.bare = true
		case strings.EqualFold(arg, "/d"), strings.EqualFold(arg, "/w"):
			opts.wide = true
		case strings.EqualFold(arg, "/l"):
			opts.lower = true
		case strings.EqualFold(arg, "/s"):
			opts.recurse = true
		case strings.EqualFold(arg, "/a"):
			f := attrFilter{set: true}
			opts.attr = &f
		case len(arg) >= 3 && strings.EqualFold(arg[:3], "/a:"):
			f, err := parseAttrFilter(arg[3:])
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: dir: %v\r\n", err)
				return 1
			}
			opts.attr = &f
		case len(arg) > 2 && strings.EqualFold(arg[:2], "/a"):
			f, err := parseAttrFilter(arg[2:])
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: dir: %v\r\n", err)
				return 1
			}
			opts.attr = &f
		case strings.EqualFold(arg, "/o"):
			opts.sort = ""
		case len(arg) >= 3 && strings.EqualFold(arg[:3], "/o:"):
			opts.sort = arg[3:]
		case len(arg) > 2 && strings.EqualFold(arg[:2], "/o"):
			opts.sort = arg[2:]
		case strings.HasPrefix(arg, "/"):
			fmt.Fprintf(ioCtx.err, "sbxshell: dir: unsupported switch %s\r\n", arg)
			return 1
		default:
			opts.patterns = append(opts.patterns, arg)
		}
	}
	if len(opts.patterns) == 0 {
		opts.patterns = []string{"*"}
	}
	if opts.attr == nil {
		f := defaultAttrFilter()
		opts.attr = &f
	}
	if _, err := parseSortSpec(opts.sort); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: dir: %v\r\n", err)
		return 1
	}
	any := false
	for _, pattern := range opts.patterns {
		matched, err := s.dirPattern(ioCtx, opts, pattern)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: dir: %v\r\n", err)
			return 1
		}
		if matched {
			any = true
		}
	}
	if !any {
		fmt.Fprintf(ioCtx.err, "File Not Found\r\n")
		return 1
	}
	if opts.recurse && !opts.bare && (opts.totalFiles > 0 || opts.totalDirs > 0) {
		fmt.Fprintln(ioCtx.out, "Total Files Listed:")
		s.writeDirSummary(ioCtx.out, opts.summaryDir, opts.totalFiles, opts.totalBytes, opts.totalDirs)
	}
	return 0
}

func (s *session) dirPattern(ioCtx cmdIO, opts *dirOptions, raw string) (bool, error) {
	if hasWildcard(raw) {
		dirPart := filepath.Dir(raw)
		pattern := filepath.Base(raw)
		if hasWildcard(dirPart) {
			return false, fmt.Errorf("wildcards in the directory component are not supported")
		}
		dir, err := resolvePath(s.state.Cwd, dirPart)
		if err != nil {
			return false, err
		}
		info, err := os.Stat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		if !info.IsDir() {
			return false, nil
		}
		return s.dirTree(ioCtx, opts, dir, pattern)
	}
	path, err := resolvePath(s.state.Cwd, raw)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if info.IsDir() {
		return s.dirTree(ioCtx, opts, path, "*")
	}
	e := fileInfoEntry(filepath.Base(path), path, info)
	if !opts.attr.allow(e) {
		return false, nil
	}
	if opts.bare {
		s.writeDirBare(ioCtx.out, opts, e, path, false)
	} else {
		fmt.Fprintf(ioCtx.out, "Directory of %s\r\n\r\n", filepath.Dir(path))
		s.writeDirDetailed(ioCtx.out, opts, []dirEntryInfo{e})
		s.writeDirSummary(ioCtx.out, filepath.Dir(path), 1, e.size, 0)
	}
	return true, nil
}

func (s *session) dirTree(ioCtx cmdIO, opts *dirOptions, dir, pattern string) (bool, error) {
	entries, err := listDirEntries(dir, true)
	if err != nil {
		return false, err
	}
	// Recurse into every real subdirectory, independent of the display filter.
	subdirs := make([]string, 0)
	for _, e := range entries {
		if e.name == "." || e.name == ".." {
			continue
		}
		if e.isDir && !e.reparse {
			subdirs = append(subdirs, e.path)
		}
	}
	sort.Slice(subdirs, func(i, j int) bool {
		return strings.ToLower(subdirs[i]) < strings.ToLower(subdirs[j])
	})
	matched := make([]dirEntryInfo, 0, len(entries))
	for _, e := range entries {
		if e.name != "." && e.name != ".." && e.name != "" {
			if !matchName(pattern, e.name) {
				continue
			}
		} else if !matchName(pattern, e.name) {
			continue
		}
		if !opts.attr.allow(e) {
			continue
		}
		matched = append(matched, e)
	}
	sortDirEntries(matched, opts.sort)
	any := len(matched) > 0
	if any {
		s.writeDirBlock(ioCtx, opts, dir, matched)
	}
	if opts.recurse {
		for _, sub := range subdirs {
			subAny, err := s.dirTree(ioCtx, opts, sub, pattern)
			if err != nil {
				return any, err
			}
			any = any || subAny
		}
	}
	return any, nil
}

func (s *session) writeDirBlock(ioCtx cmdIO, opts *dirOptions, dir string, entries []dirEntryInfo) {
	if opts.bare {
		for _, e := range entries {
			s.writeDirBare(ioCtx.out, opts, e, dir, opts.recurse)
		}
		return
	}
	fmt.Fprintf(ioCtx.out, "Directory of %s\r\n\r\n", dir)
	if opts.wide {
		s.writeDirWide(ioCtx.out, opts, entries)
	} else {
		s.writeDirDetailed(ioCtx.out, opts, entries)
	}
	files, bytes, dirs := 0, int64(0), 0
	for _, e := range entries {
		if e.isDir {
			dirs++
		} else {
			files++
			bytes += e.size
		}
	}
	opts.totalFiles += files
	opts.totalBytes += bytes
	opts.totalDirs += dirs
	if opts.summaryDir == "" {
		opts.summaryDir = dir
	}
	s.writeDirSummary(ioCtx.out, dir, files, bytes, dirs)
}

func (s *session) writeDirBare(w io.Writer, opts *dirOptions, e dirEntryInfo, dir string, full bool) {
	if e.name == "." || e.name == ".." {
		return
	}
	name := e.name
	if opts.lower {
		name = strings.ToLower(name)
	}
	if full {
		name = filepath.Join(dir, e.name)
		if opts.lower {
			name = strings.ToLower(name)
		}
	}
	fmt.Fprintf(w, "%s\r\n", name)
}

func (s *session) writeDirDetailed(w io.Writer, opts *dirOptions, entries []dirEntryInfo) {
	for _, e := range entries {
		name := e.name
		if opts.lower {
			name = strings.ToLower(name)
		}
		ts := e.mod.Format("2006/01/02  15:04")
		if e.isDir {
			fmt.Fprintf(w, "%s    %-14s %s\r\n", ts, "<DIR>", name)
		} else {
			fmt.Fprintf(w, "%s  %18d %s\r\n", ts, e.size, name)
		}
	}
}

func (s *session) writeDirWide(w io.Writer, opts *dirOptions, entries []dirEntryInfo) {
	names := make([]string, 0, len(entries))
	width := 0
	for _, e := range entries {
		name := e.name
		if opts.lower {
			name = strings.ToLower(name)
		}
		if e.isDir {
			name = "[" + name + "]"
		}
		if len(name) > width {
			width = len(name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	colWidth := width + 2
	cols := 78 / colWidth
	if cols < 1 {
		cols = 1
	}
	for i, name := range names {
		if (i+1)%cols == 0 {
			fmt.Fprintf(w, "%s\r\n", name)
		} else {
			fmt.Fprintf(w, "%-*s", colWidth, name)
		}
	}
	if len(names)%cols != 0 {
		fmt.Fprintf(w, "\r\n")
	}
}

func (s *session) writeDirSummary(w io.Writer, dir string, files int, bytes int64, dirs int) {
	fmt.Fprintf(w, "%16d File(s)%16s bytes\r\n", files, commaInt(uint64(bytes)))
	if free, ok := freeBytes(dir); ok {
		fmt.Fprintf(w, "%16d Dir(s)%16s bytes free\r\n", dirs, commaInt(free))
	} else {
		fmt.Fprintf(w, "%16d Dir(s)\r\n", dirs)
	}
}

func commaInt(n uint64) string {
	s := strconv.FormatUint(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	first := len(s) % 3
	if first == 0 {
		first = 3
	}
	b.WriteString(s[:first])
	for i := first; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func freeBytes(dir string) (uint64, bool) {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, false
	}
	return free, true
}

type sortSpec struct {
	key       byte
	reverse   bool
	dirsFirst bool
}

func parseSortSpec(spec string) (sortSpec, error) {
	ss := sortSpec{key: 'n', dirsFirst: true}
	for i := 0; i < len(spec); i++ {
		c := spec[i]
		switch c {
		case '-':
			ss.reverse = !ss.reverse
		case 'n', 'e', 's', 'd':
			ss.key = c
		case 'g':
			ss.dirsFirst = true
		default:
			return ss, fmt.Errorf("unknown sort key %q", string(c))
		}
	}
	return ss, nil
}

func sortDirEntries(entries []dirEntryInfo, spec string) {
	ss, err := parseSortSpec(spec)
	if err != nil {
		ss = sortSpec{key: 'n', dirsFirst: true}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if ss.dirsFirst && a.isDir != b.isDir {
			return a.isDir
		}
		if !ss.dirsFirst && a.isDir != b.isDir {
			return !a.isDir
		}
		less := false
		switch ss.key {
		case 's':
			less = a.size < b.size
		case 'd':
			less = a.mod.Before(b.mod)
		case 'e':
			ea, eb := strings.ToLower(filepath.Ext(a.name)), strings.ToLower(filepath.Ext(b.name))
			if ea != eb {
				less = ea < eb
			} else {
				less = strings.ToLower(a.name) < strings.ToLower(b.name)
			}
		default:
			less = strings.ToLower(a.name) < strings.ToLower(b.name)
		}
		if ss.reverse {
			return !less
		}
		return less
	})
}

func parseYesFlags(s *session, args []string, useCopyCmd, allowB bool) (bool, []string, error) {
	overwrite := false
	if useCopyCmd {
		if v, ok := s.env.get("COPYCMD"); ok {
			for _, f := range strings.Fields(v) {
				switch strings.ToLower(f) {
				case "/y":
					overwrite = true
				case "-y", "/-y":
					overwrite = false
				}
			}
		}
	}
	var rest []string
	for _, arg := range args {
		lower := strings.ToLower(arg)
		switch lower {
		case "/y":
			overwrite = true
		case "-y", "/-y":
			overwrite = false
		case "/b":
			if !allowB {
				return false, nil, fmt.Errorf("/b is not supported")
			}
		default:
			if strings.HasPrefix(arg, "/") {
				return false, nil, fmt.Errorf("unsupported switch %s", arg)
			}
			rest = append(rest, arg)
		}
	}
	return overwrite, rest, nil
}

func (s *session) expandCopySources(args []string) ([]string, error) {
	var out []string
	for _, raw := range args {
		if hasWildcard(raw) {
			matches, err := s.wildcardFiles(raw)
			if err != nil {
				return nil, err
			}
			if len(matches) == 0 {
				return nil, fmt.Errorf("File Not Found")
			}
			out = append(out, matches...)
			continue
		}
		p, err := resolvePath(s.state.Cwd, raw)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%s is a directory", p)
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *session) expandMoveSources(args []string) ([]string, error) {
	var out []string
	for _, raw := range args {
		if hasWildcard(raw) {
			matches, err := s.wildcardFiles(raw)
			if err != nil {
				return nil, err
			}
			if len(matches) == 0 {
				return nil, fmt.Errorf("File Not Found")
			}
			out = append(out, matches...)
			continue
		}
		p, err := resolvePath(s.state.Cwd, raw)
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *session) wildcardFiles(raw string) ([]string, error) {
	dirPart := filepath.Dir(raw)
	pattern := filepath.Base(raw)
	if hasWildcard(dirPart) {
		return nil, fmt.Errorf("wildcards in the directory component are not supported")
	}
	dir, err := resolvePath(s.state.Cwd, dirPart)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		if matchName(pattern, de.Name()) {
			out = append(out, filepath.Join(dir, de.Name()))
		}
	}
	return out, nil
}

func (s *session) resolveDest(raw string) (string, bool, error) {
	p, err := resolvePath(s.state.Cwd, raw)
	if err != nil {
		return "", false, err
	}
	info, err := os.Stat(p)
	if err == nil {
		return p, info.IsDir(), nil
	}
	if !os.IsNotExist(err) {
		return "", false, err
	}
	if strings.HasSuffix(raw, `\`) || strings.HasSuffix(raw, `/`) {
		return p, true, fmt.Errorf("directory not found: %s", p)
	}
	return p, false, nil
}

func copyBuiltin(s *session, args []string, ioCtx cmdIO) int {
	overwrite, rest, err := parseYesFlags(s, args, true, true)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: copy: %v\r\n", err)
		return 1
	}
	if len(rest) < 2 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("copy"))
		return 1
	}
	srcs, err := s.expandCopySources(rest[:len(rest)-1])
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: copy: %v\r\n", err)
		return 1
	}
	dst, dstIsDir, err := s.resolveDest(rest[len(rest)-1])
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: copy: %v\r\n", err)
		return 1
	}
	if len(srcs) > 1 && !dstIsDir {
		fmt.Fprintf(ioCtx.err, "sbxshell: copy: destination must be a directory when copying multiple files\r\n")
		return 1
	}
	count := 0
	for _, src := range srcs {
		target := dst
		if dstIsDir {
			target = filepath.Join(dst, filepath.Base(src))
		}
		if err := copyOneFile(src, target, overwrite); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: copy: %v\r\n", err)
			return 1
		}
		count++
	}
	fmt.Fprintf(ioCtx.out, "        %d file(s) copied.\r\n", count)
	return 0
}

func copyOneFile(src, dst string, overwrite bool) error {
	sinfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if sinfo.IsDir() {
		return fmt.Errorf("%s is a directory", src)
	}
	if dinfo, err := os.Stat(dst); err == nil {
		if os.SameFile(sinfo, dinfo) {
			return fmt.Errorf("source and destination are the same file: %s", src)
		}
		if !overwrite {
			return fmt.Errorf("destination exists: %s (use /y to overwrite)", dst)
		}
		if dinfo.IsDir() {
			return fmt.Errorf("destination is a directory: %s", dst)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !overwrite {
		flags = os.O_CREATE | os.O_WRONLY | os.O_EXCL
	}
	out, err := os.OpenFile(dst, flags, 0666)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return closeErr
	}
	return nil
}

func moveBuiltin(s *session, args []string, ioCtx cmdIO) int {
	overwrite, rest, err := parseYesFlags(s, args, false, false)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: move: %v\r\n", err)
		return 1
	}
	if len(rest) < 2 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("move"))
		return 1
	}
	srcs, err := s.expandMoveSources(rest[:len(rest)-1])
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: move: %v\r\n", err)
		return 1
	}
	dst, dstIsDir, err := s.resolveDest(rest[len(rest)-1])
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: move: %v\r\n", err)
		return 1
	}
	if len(srcs) > 1 && !dstIsDir {
		fmt.Fprintf(ioCtx.err, "sbxshell: move: destination must be a directory when moving multiple items\r\n")
		return 1
	}
	count := 0
	for _, src := range srcs {
		target := dst
		if dstIsDir {
			target = filepath.Join(dst, filepath.Base(src))
		}
		if err := moveOne(src, target, overwrite); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: move: %v\r\n", err)
			return 1
		}
		count++
	}
	fmt.Fprintf(ioCtx.out, "        %d file(s) moved.\r\n", count)
	return 0
}

func moveOne(src, dst string, overwrite bool) error {
	sinfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if dinfo, err := os.Stat(dst); err == nil {
		if os.SameFile(sinfo, dinfo) {
			return fmt.Errorf("source and destination are the same item: %s", src)
		}
		if !overwrite {
			return fmt.Errorf("destination exists: %s (use /y to overwrite)", dst)
		}
		if sinfo.IsDir() || dinfo.IsDir() {
			return fmt.Errorf("destination already exists: %s", dst)
		}
		if err := os.Remove(dst); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if sinfo.IsDir() {
		if err := copyTree(src, dst); err != nil {
			return err
		}
	} else {
		if err := copyOneFile(src, dst, false); err != nil {
			return err
		}
	}
	return os.RemoveAll(src)
}

func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fileReparse(info) {
		return fmt.Errorf("cannot move reparse point %s", src)
	}
	if !info.IsDir() {
		return copyOneFile(src, dst, false)
	}
	if err := os.Mkdir(dst, 0777); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		os.RemoveAll(dst)
		return err
	}
	for _, de := range entries {
		if err := copyTree(filepath.Join(src, de.Name()), filepath.Join(dst, de.Name())); err != nil {
			os.RemoveAll(dst)
			return err
		}
	}
	return nil
}

func fileReparse(info os.FileInfo) bool {
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && data != nil {
		return data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	}
	return info.Mode()&os.ModeSymlink != 0
}

func typeBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("type"))
		return 1
	}
	for _, raw := range args {
		if hasWildcard(raw) {
			fmt.Fprintf(ioCtx.err, "sbxshell: type: wildcards are not supported\r\n")
			return 1
		}
		target := raw
		if strings.EqualFold(raw, "nul") {
			target = os.DevNull
		} else {
			var err error
			target, err = resolvePath(s.state.Cwd, raw)
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: type: %v\r\n", err)
				return 1
			}
		}
		info, err := os.Stat(target)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: type: %v\r\n", err)
			return 1
		}
		if info.IsDir() {
			fmt.Fprintf(ioCtx.err, "sbxshell: type: %s is a directory\r\n", target)
			return 1
		}
		f, err := os.Open(target)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: type: %v\r\n", err)
			return 1
		}
		_, copyErr := io.Copy(ioCtx.out, f)
		f.Close()
		if copyErr != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: type: %v\r\n", copyErr)
			return 1
		}
	}
	return 0
}

func mkdirBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("mkdir"))
		return 1
	}
	for _, raw := range args {
		p, err := resolvePath(s.state.Cwd, raw)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: mkdir: %v\r\n", err)
			return 1
		}
		if _, err := os.Stat(p); err == nil {
			fmt.Fprintf(ioCtx.err, "A subdirectory or file %s already exists.\r\n", p)
			return 1
		}
		if err := os.MkdirAll(p, 0777); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: mkdir: %v\r\n", err)
			return 1
		}
	}
	return 0
}

type delOptions struct {
	quiet   bool
	recurse bool
	force   bool
	attr    attrFilter
}

func delBuiltin(s *session, args []string, ioCtx cmdIO) int {
	opts := delOptions{attr: defaultAttrFilter()}
	var names []string
	for _, arg := range args {
		switch {
		case strings.EqualFold(arg, "/q"):
			opts.quiet = true
		case strings.EqualFold(arg, "/s"):
			opts.recurse = true
		case strings.EqualFold(arg, "/f"):
			opts.force = true
		case strings.EqualFold(arg, "/a"):
			opts.attr = attrFilter{set: true}
		case len(arg) >= 3 && strings.EqualFold(arg[:3], "/a:"):
			f, err := parseAttrFilter(arg[3:])
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
				return 1
			}
			opts.attr = f
		case len(arg) > 2 && strings.EqualFold(arg[:2], "/a"):
			f, err := parseAttrFilter(arg[2:])
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
				return 1
			}
			opts.attr = f
		case strings.HasPrefix(arg, "/"):
			fmt.Fprintf(ioCtx.err, "sbxshell: del: unsupported switch %s\r\n", arg)
			return 1
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 0 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("del"))
		return 1
	}
	if opts.recurse && !opts.quiet {
		fmt.Fprintf(ioCtx.err, "sbxshell: del: /s requires /q (prompts are not available)\r\n")
		return 1
	}
	failed := false
	for _, raw := range names {
		if hasWildcard(raw) && !opts.quiet {
			fmt.Fprintf(ioCtx.err, "sbxshell: del: wildcard deletion requires /q (prompts are not available)\r\n")
			return 1
		}
		if !s.delOne(ioCtx, raw, &opts) {
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

func (s *session) delOne(ioCtx cmdIO, raw string, opts *delOptions) bool {
	if hasWildcard(raw) {
		dirPart := filepath.Dir(raw)
		pattern := filepath.Base(raw)
		if hasWildcard(dirPart) {
			fmt.Fprintf(ioCtx.err, "sbxshell: del: wildcards in the directory component are not supported\r\n")
			return false
		}
		dir, err := resolvePath(s.state.Cwd, dirPart)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
			return false
		}
		if _, err := os.Stat(dir); err != nil {
			fmt.Fprintf(ioCtx.err, "Could Not Find %s\r\n", raw)
			return true
		}
		found, failed := s.delTree(ioCtx, dir, pattern, opts, opts.recurse)
		if !found && !failed {
			fmt.Fprintf(ioCtx.err, "Could Not Find %s\r\n", raw)
		}
		return !failed
	}
	p, err := resolvePath(s.state.Cwd, raw)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
		return false
	}
	info, err := os.Stat(p)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "Could Not Find %s\r\n", p)
		return true
	}
	if info.IsDir() {
		if !opts.recurse {
			fmt.Fprintf(ioCtx.err, "%s is a directory; use rmdir to remove directories\r\n", p)
			return false
		}
		found, failed := s.delTree(ioCtx, p, "*", opts, true)
		if !found && !failed {
			fmt.Fprintf(ioCtx.err, "Could Not Find %s\r\n", p)
		}
		return !failed
	}
	e := fileInfoEntry(filepath.Base(p), p, info)
	if !opts.attr.allow(e) {
		fmt.Fprintf(ioCtx.err, "Could Not Find %s\r\n", p)
		return true
	}
	if err := deleteFile(p, opts.force); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
		return false
	}
	return true
}

func (s *session) delTree(ioCtx cmdIO, dir, pattern string, opts *delOptions, recurse bool) (found, failed bool) {
	entries, err := listDirEntries(dir, false)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
		return false, true
	}
	for _, e := range entries {
		if e.isDir {
			continue
		}
		if !matchName(pattern, e.name) || !opts.attr.allow(e) {
			continue
		}
		found = true
		if err := deleteFile(e.path, opts.force); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
			failed = true
		}
	}
	if !recurse {
		return found, failed
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: del: %v\r\n", err)
		return found, true
	}
	for _, de := range des {
		if !de.IsDir() {
			continue
		}
		sub := filepath.Join(dir, de.Name())
		if fi, err := os.Lstat(sub); err != nil || fileReparse(fi) {
			continue
		}
		subFound, subFailed := s.delTree(ioCtx, sub, pattern, opts, true)
		found = found || subFound
		failed = failed || subFailed
	}
	return found, failed
}

func deleteFile(path string, force bool) error {
	if force {
		if info, err := os.Lstat(path); err == nil && info.Mode()&0200 == 0 {
			_ = os.Chmod(path, 0666)
		}
	}
	return os.Remove(path)
}

func rmdirBuiltin(s *session, args []string, ioCtx cmdIO) int {
	recurse := false
	quiet := false
	var names []string
	for _, arg := range args {
		switch {
		case strings.EqualFold(arg, "/s"):
			recurse = true
		case strings.EqualFold(arg, "/q"):
			quiet = true
		case strings.HasPrefix(arg, "/"):
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: unsupported switch %s\r\n", arg)
			return 1
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 0 {
		writeBuiltinHelp(ioCtx.err, lookupBuiltin("rmdir"))
		return 1
	}
	if recurse && !quiet {
		fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: /s requires /q (prompts are not available)\r\n")
		return 1
	}
	for _, raw := range names {
		if hasWildcard(raw) {
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: wildcards are not supported\r\n")
			return 1
		}
		p, err := resolvePath(s.state.Cwd, raw)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: %v\r\n", err)
			return 1
		}
		info, err := os.Lstat(p)
		if err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: %v\r\n", err)
			return 1
		}
		if !info.IsDir() {
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: %s is not a directory\r\n", p)
			return 1
		}
		if !recurse {
			if err := os.Remove(p); err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: %v\r\n", err)
				return 1
			}
			continue
		}
		if err := removeTree(p); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: rmdir: %v\r\n", err)
			return 1
		}
	}
	return 0
}

func removeTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.IsDir() && !fileReparse(info) {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, de := range entries {
			if err := removeTree(filepath.Join(path, de.Name())); err != nil {
				return err
			}
		}
	}
	if info.Mode()&0200 == 0 {
		_ = os.Chmod(path, 0777)
	} else {
		_ = os.Chmod(path, 0666)
	}
	return os.Remove(path)
}
