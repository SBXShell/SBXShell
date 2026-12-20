package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"time"
)

// mxcInheritHelperFlag selects the hidden helper that spawns one MXC worker
// with inherited stdio. It exists so the host can keep both ends of the
// worker's stdin pipe; MXC's pipe mode only gives the host the write end.
const mxcInheritHelperFlag = "--sbxshell-mxc-inherit-helper"

const mxcInheritHelperResultVersion = 1

type mxcInheritHelperResult struct {
	Version   int                   `json:"version"`
	Error     string                `json:"error,omitempty"`
	Cancelled bool                  `json:"cancelled,omitempty"`
	ExitCode  int                   `json:"exit_code"`
	Metadata  *mxcInheritHelperMeta `json:"metadata,omitempty"`
}

type mxcInheritHelperMeta struct {
	OutputJSON   string `json:"output_json,omitempty"`
	WarningsJSON string `json:"warnings_json,omitempty"`
	OutputErr    string `json:"output_error,omitempty"`
	WarningsErr  string `json:"warnings_error,omitempty"`
}

func (r *mxcInheritHelperResult) applyMetadata(meta *mxcExitMetadata) {
	if meta == nil || r == nil || r.Metadata == nil {
		return
	}
	meta.Read = true
	meta.OutputJSON = r.Metadata.OutputJSON
	meta.WarningsJSON = r.Metadata.WarningsJSON
	if r.Metadata.OutputErr != "" {
		meta.OutputErr = fmt.Errorf("%s", r.Metadata.OutputErr)
	}
	if r.Metadata.WarningsErr != "" {
		meta.WarningsErr = fmt.Errorf("%s", r.Metadata.WarningsErr)
	}
}

// runMXCInheritHelper is the hidden helper entry point. args is os.Args[1:]:
//
//	[mxcInheritHelperFlag, requestPath, needMetadata]
//
// It reads the MXC spawn request from requestPath, runs one worker with
// inherited stdio, and replaces requestPath with a small JSON result. The host
// waits for the helper to exit before reading that result.
func runMXCInheritHelper(args []string) int {
	if len(args) != 3 || args[0] != mxcInheritHelperFlag {
		return 2
	}
	requestPath := args[1]
	needMetadata := args[2] == "1"

	request, err := os.ReadFile(requestPath)
	if err != nil {
		writeMXCInheritHelperResult(requestPath, mxcInheritHelperResult{Version: mxcInheritHelperResultVersion, Error: fmt.Sprintf("read MXC request: %v", err)})
		return 2
	}
	lib, err := loadMXCLibrary()
	if err != nil {
		writeMXCInheritHelperResult(requestPath, mxcInheritHelperResult{Version: mxcInheritHelperResultVersion, Error: fmt.Sprintf("load MXC library: %v", err)})
		return 2
	}

	var meta *mxcExitMetadata
	if needMetadata {
		meta = &mxcExitMetadata{}
	}
	code, cancelled, runErr := launchMXCInherit(lib, request, meta)
	res := mxcInheritHelperResult{
		Version:   mxcInheritHelperResultVersion,
		ExitCode:  code,
		Cancelled: cancelled,
	}
	if runErr != nil {
		res.Error = runErr.Error()
	}
	if meta != nil {
		hm := &mxcInheritHelperMeta{
			OutputJSON:   meta.OutputJSON,
			WarningsJSON: meta.WarningsJSON,
		}
		if meta.OutputErr != nil {
			hm.OutputErr = meta.OutputErr.Error()
		}
		if meta.WarningsErr != nil {
			hm.WarningsErr = meta.WarningsErr.Error()
		}
		res.Metadata = hm
	}
	if err := writeMXCInheritHelperResult(requestPath, res); err != nil {
		fmt.Fprintf(os.Stderr, "sbxshell: shell helper: %v\n", err)
		return 2
	}
	if runErr != nil {
		return 2
	}
	if cancelled {
		return mxcCancelledExitCode
	}
	return code
}

func writeMXCInheritHelperResult(path string, res mxcInheritHelperResult) error {
	body, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("marshal shell helper result: %w", err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return fmt.Errorf("write shell helper result: %w", err)
	}
	return nil
}

// launchMXCInherit runs one MXC worker with inherited stdio. The caller
// (the hidden helper) owns the real std handles: stdin is the read end of the
// host's relay pipe, and stdout/stderr are the relay pipes. The host keeps its
// own copy of the stdin read end so bytes the worker or its children never
// consumed can be recovered after it exits.
func launchMXCInherit(rt mxcRuntime, request []byte, metadata *mxcExitMetadata) (int, bool, error) {
	spawner, ok := rt.(mxcExtendedSpawner)
	if !ok {
		return 1, false, fmt.Errorf("MXC extended spawn is unavailable, so the shell worker cannot inherit pipes")
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	child, err := spawner.SpawnExtended(request, mxcSpawnStdioInherit)
	if err != nil {
		return 1, false, err
	}
	var (
		cancelSignal bool
		killErr      error
		waitErr      error
		fatalErr     error
		terminal     bool
		timedOut     bool
		exitCode     int32
		freedEarly   bool
	)
	for {
		if !cancelSignal {
			select {
			case <-sigCh:
				cancelSignal = true
				if err := child.Kill(); err != nil {
					killErr = fmt.Errorf("MXC kill on interrupt: %w", err)
					break
				}
			default:
			}
			if killErr != nil {
				break
			}
		}

		exit, running, timed, err := child.TryWait()
		if err != nil {
			waitErr = fmt.Errorf("MXC try-wait: %w", err)
			if !cancelSignal {
				if killErr = child.Kill(); killErr != nil {
					killErr = fmt.Errorf("MXC kill after wait failure: %w", killErr)
				}
			}
			break
		}
		if !running {
			if metadata != nil {
				if waiter, ok := child.(mxcTerminalWaiter); ok {
					waitExit, waitTimedOut, err := waiter.WaitTerminal()
					if err != nil {
						waitErr = fmt.Errorf("MXC terminal wait: %w", err)
						terminal = true
						break
					}
					exit = waitExit
					timed = waitTimedOut
				}
			}
			exitCode = exit
			timedOut = timed
			terminal = true
			break
		}
		time.Sleep(mxcPollInterval)
	}

	if killErr != nil {
		if err := child.Free(); err != nil {
			fatalErr = fmt.Errorf("MXC sandbox free after kill failure: %w", err)
		} else {
			freedEarly = true
		}
	}

	if metadata != nil {
		metadata.Read = true
		if reader, ok := child.(mxcMetadataReader); ok && !freedEarly {
			metadata.OutputJSON, metadata.OutputErr = reader.OutputMetadata()
			metadata.WarningsJSON, metadata.WarningsErr = reader.Warnings()
		} else {
			metadata.OutputErr = fmt.Errorf("MXC output metadata is unavailable")
			metadata.WarningsErr = fmt.Errorf("MXC warnings metadata is unavailable")
		}
	}

	if !freedEarly {
		if err := child.Free(); err != nil && fatalErr == nil {
			fatalErr = fmt.Errorf("MXC sandbox free: %w", err)
		}
	}

	if waitErr != nil {
		return 1, false, waitErr
	}
	if fatalErr != nil {
		return 1, false, fatalErr
	}
	if killErr != nil {
		return 1, false, killErr
	}
	if err := mxcTerminalError(terminal, timedOut); err != nil && !cancelSignal {
		return 1, false, err
	}
	if cancelSignal {
		return mxcCancelledExitCode, true, nil
	}
	if timedOut {
		return 1, false, fmt.Errorf("MXC reported a timeout even though the request timeout is 0")
	}
	return int(exitCode), false, nil
}
