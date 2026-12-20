package shell

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

func echoBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		if s.echo {
			_, err := io.WriteString(ioCtx.out, "ECHO is on.\r\n")
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: echo: %v\r\n", err)
				return 1
			}
		} else {
			_, err := io.WriteString(ioCtx.out, "ECHO is off.\r\n")
			if err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: echo: %v\r\n", err)
				return 1
			}
		}
		return 0
	}
	if len(args) == 1 {
		switch strings.ToLower(args[0]) {
		case "on":
			s.echo = true
			return 0
		case "off":
			s.echo = false
			return 0
		}
	}
	if _, err := io.WriteString(ioCtx.out, strings.Join(args, " ")+"\r\n"); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: echo: %v\r\n", err)
		return 1
	}
	return 0
}

func setBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		for _, entry := range s.env.visible() {
			if _, err := fmt.Fprintf(ioCtx.out, "%s=%s\r\n", entry.name, entry.value); err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: set: %v\r\n", err)
				return 1
			}
		}
		return 0
	}
	if strings.HasPrefix(args[0], "/") {
		switch strings.ToLower(args[0]) {
		case "/a", "/p":
			fmt.Fprintf(ioCtx.err, "sbxshell: set: %s is not supported in this shell\r\n", args[0])
			return 1
		}
	}
	text := strings.Join(args, " ")
	if eq := strings.IndexByte(text, '='); eq >= 0 {
		name := strings.TrimSpace(text[:eq])
		value := text[eq+1:]
		if !validEnvName(name) || strings.HasPrefix(name, "=") {
			fmt.Fprintf(ioCtx.err, "sbxshell: set: invalid environment variable name %q\r\n", name)
			return 1
		}
		if isMXCOwnedValue(strings.ToLower(name)) {
			fmt.Fprintf(ioCtx.err, "sbxshell: set: %s is owned by MXC and cannot be changed\r\n", name)
			return 1
		}
		if !validEnvValue(value) {
			fmt.Fprintf(ioCtx.err, "sbxshell: set: value for %s is too long\r\n", name)
			return 1
		}
		if value == "" {
			s.env.remove(name)
		} else {
			s.env.set(name, value)
		}
		return 0
	}
	prefix := strings.ToLower(text)
	for _, entry := range s.env.visible() {
		if strings.HasPrefix(strings.ToLower(entry.name), prefix) {
			if _, err := fmt.Fprintf(ioCtx.out, "%s=%s\r\n", entry.name, entry.value); err != nil {
				fmt.Fprintf(ioCtx.err, "sbxshell: set: %v\r\n", err)
				return 1
			}
		}
	}
	return 0
}

func pathBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		value, _ := s.env.get("PATH")
		if _, err := fmt.Fprintf(ioCtx.out, "PATH=%s\r\n", value); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: path: %v\r\n", err)
			return 1
		}
		return 0
	}
	s.env.set("PATH", strings.Join(args, " "))
	return 0
}

func verBuiltin(s *session, args []string, ioCtx cmdIO) int {
	v := windows.RtlGetVersion()
	if _, err := fmt.Fprintf(ioCtx.out, "Microsoft Windows [Version %d.%d.%d]\r\n",
		v.MajorVersion, v.MinorVersion, v.BuildNumber); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: ver: %v\r\n", err)
		return 1
	}
	if _, err := fmt.Fprintf(ioCtx.out, "sbxshell %s\r\n", s.version); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: ver: %v\r\n", err)
		return 1
	}
	return 0
}

func exitBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) > 0 && strings.EqualFold(args[0], "/b") {
		args = args[1:]
	}
	if len(args) > 1 {
		fmt.Fprintf(ioCtx.err, "sbxshell: exit: too many arguments\r\n")
		return 1
	}
	code := s.state.ErrorLevel
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n < -2147483648 || n > 2147483647 {
			fmt.Fprintf(ioCtx.err, "sbxshell: exit: invalid exit code %q\r\n", args[0])
			return 1
		}
		code = n
	}
	s.exitRequested = true
	s.exitCode = code
	s.state.ErrorLevel = code
	return code
}

func helpBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) == 0 {
		if _, err := io.WriteString(ioCtx.out, fullHelp(s.version, s.state.Cwd)); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: help: %v\r\n", err)
			return 1
		}
		return 0
	}
	target := lookupBuiltin(args[0])
	if target == nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: help: no help for %q\r\n", args[0])
		return 1
	}
	writeBuiltinHelp(ioCtx.out, target)
	return 0
}

func remBuiltin(s *session, args []string, ioCtx cmdIO) int { return 0 }

func cdBuiltin(s *session, args []string, ioCtx cmdIO) int {
	if len(args) > 0 && strings.EqualFold(args[0], "/d") {
		args = args[1:]
	}
	if len(args) == 0 {
		if _, err := fmt.Fprintf(ioCtx.out, "%s\r\n", s.state.Cwd); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: cd: %v\r\n", err)
			return 1
		}
		return 0
	}
	target := strings.Join(args, " ")
	if target == "" {
		if _, err := fmt.Fprintf(ioCtx.out, "%s\r\n", s.state.Cwd); err != nil {
			fmt.Fprintf(ioCtx.err, "sbxshell: cd: %v\r\n", err)
			return 1
		}
		return 0
	}
	if filepath.VolumeName(target) != "" && !filepath.IsAbs(target) {
		fmt.Fprintf(ioCtx.err, "sbxshell: cd: drive-relative path %q is not supported; use a full path\r\n", target)
		return 1
	}
	if filepath.VolumeName(target) == "" && strings.HasPrefix(target, `\`) && !strings.HasPrefix(target, `\\`) {
		target = filepath.VolumeName(s.state.Cwd) + target
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(s.state.Cwd, target)
	}
	target = filepath.Clean(target)
	info, err := os.Stat(target)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: cd: %v\r\n", err)
		return 1
	}
	if !info.IsDir() {
		fmt.Fprintf(ioCtx.err, "sbxshell: cd: %s is not a directory\r\n", target)
		return 1
	}
	s.state.Cwd = target
	return 0
}
