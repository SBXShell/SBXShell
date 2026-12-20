package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// shellCaptureReportLimit caps the number of denial entries printed for one
	// command. The rest are summarized on one line.
	shellCaptureReportLimit = 20
	// shellCaptureWarningLimit caps the number of distinct MXC warnings printed.
	shellCaptureWarningLimit = 10
	// shellCaptureReadLimit keeps a corrupt or unexpected capture file from
	// being read without bound.
	shellCaptureReadLimit = 16 << 20
	shellCaptureTextLimit = 512
	shellCaptureWarnLimit = 256
)

type shellCaptureRun struct {
	dir           string
	requestedPath string
}

type shellCapturePaths struct {
	actual  string
	verbose string
	etl     string
}

func newShellCaptureRun() (*shellCaptureRun, error) {
	dir, err := os.MkdirTemp("", "sbxshell-capture-")
	if err != nil {
		return nil, fmt.Errorf("create shell capture temp directory: %w", err)
	}
	return &shellCaptureRun{
		dir:           dir,
		requestedPath: filepath.Join(dir, "capture.json"),
	}, nil
}

// OutputPath is the capture document path placed in the MXC request. MXC uses
// it to derive its own run-qualified filename; the actual path comes back in
// the output metadata.
func (c *shellCaptureRun) OutputPath() string {
	if c == nil {
		return ""
	}
	return c.requestedPath
}

// Finish prints the diagnostic report and removes every capture file the run
// created. It must run after the worker's stderr and before the next prompt.
// A nil receiver is a no-op so non-capture callers can use it unconditionally.
func (c *shellCaptureRun) Finish(stderr io.Writer, meta *mxcExitMetadata, errorLevel int, failed bool) {
	if c == nil {
		return
	}
	var paths shellCapturePaths
	if meta != nil && meta.Read {
		paths = c.report(stderr, meta, errorLevel, failed)
	}
	removeShellCapturePath(stderr, paths.actual)
	removeShellCapturePath(stderr, paths.verbose)
	removeShellCapturePath(stderr, paths.etl)
	if err := os.RemoveAll(c.dir); err != nil {
		fmt.Fprintf(stderr, "sbxshell: capture cleanup could not remove %s: %v\n", c.dir, err)
	}
	c.dir = ""
}

func (c *shellCaptureRun) report(stderr io.Writer, meta *mxcExitMetadata, errorLevel int, failed bool) shellCapturePaths {
	var paths shellCapturePaths

	if meta.OutputErr != nil {
		fmt.Fprintf(stderr, "sbxshell: capture diagnostics: MXC output metadata unavailable: %v\n", meta.OutputErr)
	}
	if meta.WarningsErr != nil {
		fmt.Fprintf(stderr, "sbxshell: capture diagnostics: MXC warnings unavailable: %v\n", meta.WarningsErr)
	}
	if meta.WarningsJSON != "" {
		reportShellCaptureWarnings(stderr, meta.WarningsJSON)
	}
	if meta.OutputJSON == "" {
		if meta.OutputErr == nil {
			fmt.Fprintln(stderr, "sbxshell: capture diagnostics: MXC produced no output metadata.")
		}
		return paths
	}

	var doc shellCaptureMetadata
	if err := json.Unmarshal([]byte(meta.OutputJSON), &doc); err != nil {
		fmt.Fprintf(stderr, "sbxshell: capture diagnostics: MXC output metadata is not valid JSON: %v\n", err)
		return paths
	}
	if doc.CaptureDenials != nil {
		if p := doc.CaptureDenials.OutputPath; p != "" {
			if shellCapturePathOK(p) {
				paths.actual = p
				paths.verbose = shellCaptureVerboseSibling(p)
				paths.etl = doc.CaptureDenials.ETLPath
			} else {
				fmt.Fprintf(stderr, "sbxshell: capture diagnostics: MXC reported an invalid capture output path %q\n", p)
			}
		}
	}
	if doc.CaptureDenialsError != nil {
		if paths.etl == "" {
			paths.etl = doc.CaptureDenialsError.ETLPath
		}
		message := strings.TrimSpace(doc.CaptureDenialsError.Message)
		if message == "" {
			message = "MXC did not provide a message"
		}
		fmt.Fprintf(stderr, "sbxshell: capture diagnostics failed: %s\n", shellCaptureShort(message, shellCaptureTextLimit))
	}
	if paths.etl != "" && !shellCapturePathOK(paths.etl) {
		fmt.Fprintf(stderr, "sbxshell: capture cleanup skipped invalid ETL path %q\n", paths.etl)
		paths.etl = ""
	}
	if doc.CaptureDenials == nil {
		if doc.CaptureDenialsError == nil {
			fmt.Fprintln(stderr, "sbxshell: capture diagnostics: MXC metadata contained neither captureDenials nor captureDenialsError.")
		}
		return paths
	}
	if paths.actual == "" {
		fmt.Fprintln(stderr, "sbxshell: capture diagnostics: MXC reported captureDenials without a usable outputPath.")
		return paths
	}

	actionable, err := readShellCaptureFile(paths.actual)
	if err != nil {
		fmt.Fprintf(stderr, "sbxshell: could not read recorded denials (%s): %v\n", paths.actual, err)
		return paths
	}
	var file shellCaptureFile
	if err := json.Unmarshal(actionable, &file); err != nil {
		fmt.Fprintf(stderr, "sbxshell: recorded denials file is not valid JSON (%s): %v\n", paths.actual, err)
		return paths
	}

	collector := &shellCaptureCollector{byKey: make(map[string]*shellCaptureEntry)}
	collector.addActionable(file.Denials)
	truncated := file.Summary.DeniedResourcesTruncated || doc.CaptureDenials.DeniedResourcesTruncated

	if failed {
		verbose, err := readShellCaptureFile(paths.verbose)
		if err != nil {
			fmt.Fprintf(stderr, "sbxshell: could not read verbose capture diagnostics (%s): %v\n", paths.verbose, err)
		} else {
			var verboseDoc shellCaptureVerboseFile
			if err := json.Unmarshal(verbose, &verboseDoc); err != nil {
				fmt.Fprintf(stderr, "sbxshell: verbose capture diagnostics are not valid JSON (%s): %v\n", paths.verbose, err)
			} else {
				if verboseDoc.Summary.AggregateGroupsTruncated ||
					verboseDoc.Summary.ProcessedEventsTruncated ||
					verboseDoc.Summary.ActionableLimitReached ||
					verboseDoc.Summary.OverflowOccurrences > 0 {
					truncated = true
				}
				collector.addUnsupportedObjects(verboseDoc.Signatures)
			}
		}
	}

	entries := collector.sorted()
	if len(entries) == 0 {
		// The capture can contain only UI/registry noise. Say nothing on
		// success, and do not turn a builtin such as "exit" into a denial
		// report just because the worker's own startup was recorded.
		return paths
	}

	header := "sbxshell: recorded denials (MXC captureDenials block mode; recorded access checks, not proof that they caused the exit code):"
	if failed && errorLevel != 0 {
		header = fmt.Sprintf("sbxshell: recorded denials (MXC captureDenials block mode; recorded access checks, not proof that they caused exit code %d):", errorLevel)
	}
	fmt.Fprintln(stderr, header)
	limit := len(entries)
	if limit > shellCaptureReportLimit {
		limit = shellCaptureReportLimit
	}
	for _, entry := range entries[:limit] {
		fmt.Fprintf(stderr, "  %s\n", entry.line())
	}
	if len(entries) > limit {
		fmt.Fprintf(stderr, "  ... and %d more recorded denials\n", len(entries)-limit)
	}
	if truncated {
		fmt.Fprintln(stderr, "  MXC reported that the recorded denial set was truncated.")
	}
	return paths
}

func removeShellCapturePath(stderr io.Writer, path string) {
	if path == "" {
		return
	}
	if !shellCapturePathOK(path) {
		fmt.Fprintf(stderr, "sbxshell: capture cleanup skipped invalid path %q\n", path)
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "sbxshell: capture cleanup could not remove %s: %v\n", path, err)
	}
}

func shellCaptureVerboseSibling(path string) string {
	ext := filepath.Ext(path)
	if strings.EqualFold(ext, ".json") {
		return strings.TrimSuffix(path, ext) + ".verbose.json"
	}
	return path + ".verbose.json"
}

func shellCapturePathOK(path string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Clean(path) == path
}

func readShellCaptureFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("path is a directory")
	}
	if info.Size() > shellCaptureReadLimit {
		return nil, fmt.Errorf("file is %d bytes, above the %d-byte read limit", info.Size(), shellCaptureReadLimit)
	}
	return os.ReadFile(path)
}

func shellCaptureShort(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, s)
	s = strings.TrimSpace(s)
	if max > 0 {
		if runes := []rune(s); len(runes) > max {
			s = string(runes[:max]) + "..."
		}
	}
	return s
}

func reportShellCaptureWarnings(stderr io.Writer, raw string) {
	var warnings []string
	if err := json.Unmarshal([]byte(raw), &warnings); err != nil {
		fmt.Fprintf(stderr, "sbxshell: MXC warnings are not a JSON string array: %v\n", err)
		return
	}
	seen := make(map[string]bool)
	shown := 0
	for _, warning := range warnings {
		clean := shellCaptureShort(warning, shellCaptureWarnLimit)
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		if shown >= shellCaptureWarningLimit {
			fmt.Fprintln(stderr, "sbxshell: ... additional MXC warnings suppressed")
			break
		}
		fmt.Fprintf(stderr, "sbxshell: MXC warning: %s\n", clean)
		shown++
	}
}

type shellCaptureMetadata struct {
	CaptureDenials      *shellCaptureDenialsMeta  `json:"captureDenials"`
	CaptureDenialsError *shellCaptureDenialsError `json:"captureDenialsError"`
}

type shellCaptureDenialsMeta struct {
	OutputPath               string `json:"outputPath"`
	ExitCode                 int    `json:"exitCode"`
	TotalDenials             int    `json:"totalDenials"`
	DeniedResourcesTruncated bool   `json:"deniedResourcesTruncated"`
	ETLPath                  string `json:"etlPath"`
}

type shellCaptureDenialsError struct {
	Message string `json:"message"`
	ETLPath string `json:"etlPath"`
}

type shellCaptureFile struct {
	Denials []shellCaptureDenial `json:"denials"`
	Summary struct {
		ExitCode                 int  `json:"exitCode"`
		TotalDenials             int  `json:"totalDenials"`
		DeniedResourcesTruncated bool `json:"deniedResourcesTruncated"`
	} `json:"summary"`
}

type shellCaptureDenial struct {
	Resource     string `json:"resource"`
	ResourceType string `json:"resourceType"`
	AccessType   string `json:"accessType"`
}

type shellCaptureVerboseFile struct {
	Signatures []shellCaptureVerboseSignature `json:"signatures"`
	Summary    struct {
		TotalOccurrences              int  `json:"totalOccurrences"`
		OverflowOccurrences           int  `json:"overflowOccurrences"`
		ActionableOverflowOccurrences int  `json:"actionableOverflowOccurrences"`
		AggregateGroupsTruncated      bool `json:"aggregateGroupsTruncated"`
		ProcessedEventsTruncated      bool `json:"processedEventsTruncated"`
		ActionableLimitReached        bool `json:"actionableLimitReached"`
	} `json:"summary"`
}

type shellCaptureVerboseSignature struct {
	Signature struct {
		Reason       string              `json:"reason"`
		ResourceType string              `json:"resourceType"`
		AccessType   string              `json:"accessType"`
		Properties   [][]json.RawMessage `json:"properties"`
	} `json:"signature"`
	Count int `json:"count"`
}

type shellCaptureEntry struct {
	key         string
	resource    string
	objectType  string
	accessType  string
	resourceTy  string
	count       int
	order       int
	priority    int
	unsupported bool
}

type shellCaptureCollector struct {
	entries []*shellCaptureEntry
	byKey   map[string]*shellCaptureEntry
	order   int
}

func (c *shellCaptureCollector) add(entry *shellCaptureEntry) {
	if existing, ok := c.byKey[entry.key]; ok {
		existing.count += entry.count
		return
	}
	entry.order = c.order
	c.order++
	c.byKey[entry.key] = entry
	c.entries = append(c.entries, entry)
}

func (c *shellCaptureCollector) sorted() []*shellCaptureEntry {
	sort.SliceStable(c.entries, func(i, j int) bool {
		if c.entries[i].priority != c.entries[j].priority {
			return c.entries[i].priority < c.entries[j].priority
		}
		return c.entries[i].order < c.entries[j].order
	})
	return c.entries
}

func (c *shellCaptureCollector) addActionable(denials []shellCaptureDenial) {
	for _, denial := range denials {
		resourceType := strings.ToLower(strings.TrimSpace(denial.ResourceType))
		if !shellCaptureActionableType(resourceType) {
			// UI and registry access checks are noise for this shell. Only the
			// user-actionable file, network, and capability checks are shown.
			continue
		}
		accessType := strings.ToLower(strings.TrimSpace(denial.AccessType))
		if accessType == "" {
			accessType = "unknown"
		}
		resource := denial.Resource
		if resource == "" {
			resource = "(no resource reported)"
		}
		c.add(&shellCaptureEntry{
			key:        "a\x00" + resourceType + "\x00" + accessType + "\x00" + resource,
			resource:   resource,
			resourceTy: resourceType,
			accessType: accessType,
			count:      1,
			priority:   shellCapturePriority(resourceType),
		})
	}
}

func (c *shellCaptureCollector) addUnsupportedObjects(signatures []shellCaptureVerboseSignature) {
	for _, entry := range signatures {
		if !strings.EqualFold(entry.Signature.Reason, "unsupportedObjectType") {
			continue
		}
		name, objectType := shellCaptureObject(entry.Signature.Properties)
		if name == "" && objectType == "" {
			name = "(object not identified)"
		} else if name == "" {
			name = objectType
			objectType = ""
		} else if objectType == "" && strings.EqualFold(entry.Signature.ResourceType, "ui") {
			objectType = "UI"
		}
		count := entry.Count
		if count <= 0 {
			count = 1
		}
		c.add(&shellCaptureEntry{
			key:         "u\x00" + objectType + "\x00" + name,
			resource:    name,
			objectType:  objectType,
			count:       count,
			priority:    1,
			unsupported: true,
		})
	}
}

func shellCaptureActionableType(resourceType string) bool {
	switch resourceType {
	case "file", "network", "capability":
		return true
	default:
		return false
	}
}

func shellCapturePriority(resourceType string) int {
	switch resourceType {
	case "file", "network", "capability":
		return 0
	case "other", "ui":
		return 2
	default:
		return 3
	}
}

func shellCaptureObject(properties [][]json.RawMessage) (name, objectType string) {
	for _, pair := range properties {
		if len(pair) < 2 {
			continue
		}
		key, ok := shellCaptureJSONString(pair[0])
		if !ok {
			continue
		}
		value, ok := shellCaptureJSONString(pair[1])
		if !ok {
			value = strings.TrimSpace(string(pair[1]))
		}
		switch strings.ToLower(key) {
		case "objectname", "resource":
			if name == "" {
				name = value
			}
		case "objecttype":
			if objectType == "" {
				objectType = value
			}
		}
	}
	return name, objectType
}

func shellCaptureJSONString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func (e *shellCaptureEntry) line() string {
	if e.unsupported {
		label := "unsupported object"
		if t := shellCaptureShort(e.objectType, 64); t != "" {
			label += " " + t
		}
		name := shellCaptureShort(e.resource, shellCaptureTextLimit)
		if name == "" {
			name = "(object not identified)"
		}
		line := fmt.Sprintf("[%s] %s", label, name)
		if e.count > 1 {
			line += fmt.Sprintf(" (recorded %d times)", e.count)
		}
		return line
	}
	resourceType := shellCaptureShort(e.resourceTy, 64)
	if resourceType == "" {
		resourceType = "unknown"
	}
	accessType := shellCaptureShort(e.accessType, 64)
	if accessType == "" {
		accessType = "unknown"
	}
	resource := shellCaptureShort(e.resource, shellCaptureTextLimit)
	if resource == "" {
		resource = "(no resource reported)"
	}
	line := fmt.Sprintf("[%s %s] %s", resourceType, accessType, resource)
	if e.count > 1 {
		line += fmt.Sprintf(" (recorded %d times)", e.count)
	}
	return line
}
