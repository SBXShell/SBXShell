package shell

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	frameData  = byte('D')
	frameState = byte('S')

	maxFramePayload = 16 << 20
	maxStatePayload = 1 << 20
	maxDiagnostic   = 64 << 10

	maxEnvName    = 1024
	maxEnvValue   = 32767
	maxEnvEntries = 8192
	maxEnvTotal   = 1 << 20
)

// StateUpdate is the worker's state report on the framed stderr channel. Only
// changes to the worker's own environment are reported; the parent applies
// them on top of the session environment it passed in.
type StateUpdate struct {
	Cwd           string   `json:"cwd"`
	EnvChanges    []string `json:"env_changes,omitempty"`
	EnvUnset      []string `json:"env_unset,omitempty"`
	ErrorLevel    int      `json:"errorlevel"`
	ExitRequested bool     `json:"exit_requested,omitempty"`
	ExitCode      int      `json:"exit_code,omitempty"`
}

// FramedWriter writes user stderr as DATA frames and the final state as a
// STATE frame. It is safe for concurrent use.
type FramedWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

// NewFramedWriter returns a writer that frames all bytes written to it as DATA.
func NewFramedWriter(w io.Writer) *FramedWriter {
	if w == nil {
		w = io.Discard
	}
	return &FramedWriter{w: w}
}

func (fw *FramedWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if fw.err != nil {
		return 0, fw.err
	}
	if err := writeFrame(fw.w, frameData, p); err != nil {
		fw.err = err
		return 0, err
	}
	return len(p), nil
}

// SendState writes the final STATE frame. It must be the last thing written to
// the control stream.
func (fw *FramedWriter) SendState(u StateUpdate) error {
	if err := validateStateUpdate(u); err != nil {
		return err
	}
	body, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("marshal state frame: %w", err)
	}
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if fw.err != nil {
		return fw.err
	}
	if err := writeFrame(fw.w, frameState, body); err != nil {
		fw.err = err
		return err
	}
	return nil
}

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.LittleEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	return writeFull(w, payload)
}

func writeFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// Decoder demultiplexes the worker's framed stderr. DATA frames are forwarded
// to w; the final STATE frame is retained for Result.
type Decoder struct {
	mu        sync.Mutex
	w         io.Writer
	buf       []byte
	state     StateUpdate
	stateSeen bool
	err       error
	tail      []byte
}

// NewDecoder returns a decoder that forwards DATA to w.
func NewDecoder(w io.Writer) *Decoder {
	if w == nil {
		w = io.Discard
	}
	return &Decoder{w: w}
}

func (d *Decoder) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return 0, d.err
	}
	d.buf = append(d.buf, p...)
	if err := d.process(); err != nil {
		d.err = err
		return 0, err
	}
	return len(p), nil
}

func (d *Decoder) process() error {
	for {
		if len(d.buf) < 5 {
			return nil
		}
		typ := d.buf[0]
		n := int(binary.LittleEndian.Uint32(d.buf[1:5]))
		limit := maxFramePayload
		if typ == frameState {
			limit = maxStatePayload
		}
		if typ != frameData && typ != frameState {
			return fmt.Errorf("stderr control frame has unknown type 0x%02x", typ)
		}
		if n < 0 || n > limit {
			return fmt.Errorf("stderr control frame is too large (%d bytes)", n)
		}
		if len(d.buf) < 5+n {
			return nil
		}
		body := d.buf[5 : 5+n]
		switch typ {
		case frameData:
			if d.stateSeen {
				return errors.New("stderr DATA frame follows the STATE frame")
			}
			if err := writeFull(d.w, body); err != nil {
				return fmt.Errorf("write user stderr: %w", err)
			}
			d.remember(body)
		case frameState:
			if d.stateSeen {
				return errors.New("duplicate STATE frame")
			}
			var u StateUpdate
			if err := json.Unmarshal(body, &u); err != nil {
				return fmt.Errorf("decode STATE frame: %w", err)
			}
			if err := validateStateUpdate(u); err != nil {
				return fmt.Errorf("invalid STATE frame: %w", err)
			}
			d.state = u
			d.stateSeen = true
		}
		d.buf = d.buf[5+n:]
	}
}

func (d *Decoder) remember(p []byte) {
	if len(p) >= maxDiagnostic {
		d.tail = append(d.tail[:0], p[len(p)-maxDiagnostic:]...)
		return
	}
	if len(d.tail)+len(p) > maxDiagnostic {
		drop := len(d.tail) + len(p) - maxDiagnostic
		d.tail = d.tail[drop:]
	}
	d.tail = append(d.tail, p...)
}

// Tail returns the tail of forwarded user stderr, for short diagnostics. It is
// not part of the control protocol.
func (d *Decoder) Tail() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(d.tail)
}

// Result returns the final state. It succeeds only when the stream ended on a
// complete STATE frame with no trailing bytes.
func (d *Decoder) Result() (StateUpdate, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return StateUpdate{}, false, d.err
	}
	if len(d.buf) != 0 {
		return StateUpdate{}, false, fmt.Errorf("stderr control stream ended with %d incomplete bytes", len(d.buf))
	}
	if !d.stateSeen {
		return StateUpdate{}, false, errors.New("worker exited without a STATE frame")
	}
	return d.state, true, nil
}

func validateStateUpdate(u StateUpdate) error {
	if u.Cwd == "" || len(u.Cwd) > 32767 || strings.IndexByte(u.Cwd, 0) >= 0 {
		return fmt.Errorf("invalid working directory")
	}
	if !filepath.IsAbs(u.Cwd) || filepath.Clean(u.Cwd) != u.Cwd {
		return fmt.Errorf("working directory is not a clean absolute path")
	}
	if u.ErrorLevel < math.MinInt32 || u.ErrorLevel > math.MaxInt32 {
		return fmt.Errorf("errorlevel %d is out of range", u.ErrorLevel)
	}
	if err := validateEnvNames(u.EnvUnset); err != nil {
		return fmt.Errorf("invalid unset names: %w", err)
	}
	changed := make(map[string]struct{}, len(u.EnvChanges))
	for _, entry := range u.EnvChanges {
		name, value, ok := splitEnvEntry(entry)
		if !ok || !validEnvName(name) || !validEnvValue(value) {
			return fmt.Errorf("invalid environment change")
		}
		key := strings.ToLower(name)
		if isMXCOwnedValue(key) {
			return fmt.Errorf("environment change tries to set MXC-owned %q", name)
		}
		if _, dup := changed[key]; dup {
			return fmt.Errorf("duplicate environment change for %q", name)
		}
		changed[key] = struct{}{}
	}
	for _, name := range u.EnvUnset {
		if !validEnvName(name) {
			return fmt.Errorf("invalid unset name")
		}
		key := strings.ToLower(name)
		if isMXCOwnedValue(key) {
			return fmt.Errorf("environment change tries to unset MXC-owned %q", name)
		}
		if _, dup := changed[key]; dup {
			return fmt.Errorf("environment name %q is both changed and unset", name)
		}
	}
	return nil
}

// ApplyStateUpdate validates u, applies its environment delta to base, and
// returns the final session state.
func ApplyStateUpdate(base []string, u StateUpdate) (State, error) {
	if err := validateStateUpdate(u); err != nil {
		return State{}, err
	}
	es := newEnvSet(base)
	for _, name := range u.EnvUnset {
		es.remove(name)
	}
	for _, entry := range u.EnvChanges {
		name, value, _ := splitEnvEntry(entry)
		es.set(name, value)
	}
	env := es.slice()
	if err := validateEnv(env); err != nil {
		return State{}, err
	}
	return State{Cwd: u.Cwd, Env: env, ErrorLevel: u.ErrorLevel}, nil
}

func validateEnvNames(names []string) error {
	if len(names) > maxEnvEntries {
		return fmt.Errorf("too many environment names")
	}
	for _, name := range names {
		if !validEnvName(name) {
			return fmt.Errorf("malformed environment name")
		}
	}
	return nil
}

func validateEnv(env []string) error {
	if len(env) > maxEnvEntries {
		return fmt.Errorf("environment has too many entries")
	}
	total := 0
	seen := make(map[string]struct{}, len(env))
	for _, entry := range env {
		name, value, ok := splitEnvEntry(entry)
		if !ok || !validEnvName(name) || !validEnvValue(value) {
			return fmt.Errorf("malformed environment entry")
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate environment name %q", name)
		}
		seen[key] = struct{}{}
		total += len(entry) + 1
		if total > maxEnvTotal {
			return fmt.Errorf("environment is too large")
		}
	}
	return nil
}

func validEnvName(name string) bool {
	if name == "" || len(name) > maxEnvName || strings.IndexByte(name, '=') >= 0 || strings.IndexByte(name, 0) >= 0 {
		// Hidden per-drive variables are written "=C:=C:\...".
		if strings.HasPrefix(name, "=") && len(name) > 1 && len(name) <= maxEnvName &&
			strings.IndexByte(name[1:], '=') < 0 && strings.IndexByte(name, 0) < 0 {
			return true
		}
		return false
	}
	return true
}

func validEnvValue(value string) bool {
	return len(value) <= maxEnvValue && strings.IndexByte(value, 0) < 0
}

func splitEnvEntry(entry string) (name, value string, ok bool) {
	if entry == "" {
		return "", "", false
	}
	if entry[0] == '=' {
		i := strings.IndexByte(entry[1:], '=')
		if i < 0 {
			return "", "", false
		}
		i++
		if i <= 1 {
			return "", "", false
		}
		return entry[:i], entry[i+1:], true
	}
	i := strings.IndexByte(entry, '=')
	if i <= 0 {
		return "", "", false
	}
	return entry[:i], entry[i+1:], true
}

func isMXCOwnedValue(lowerName string) bool {
	switch lowerName {
	case "temp", "tmp", "localappdata":
		return true
	}
	return false
}

type envEntry struct {
	name  string
	value string
}

type envSet struct {
	m map[string]envEntry
}

func newEnvSet(entries []string) *envSet {
	es := &envSet{m: make(map[string]envEntry, len(entries))}
	for _, entry := range entries {
		name, value, ok := splitEnvEntry(entry)
		if !ok {
			continue
		}
		es.m[strings.ToLower(name)] = envEntry{name: name, value: value}
	}
	return es
}

func (e *envSet) clone() *envSet {
	c := &envSet{m: make(map[string]envEntry, len(e.m))}
	for k, v := range e.m {
		c.m[k] = v
	}
	return c
}

func (e *envSet) get(name string) (string, bool) {
	entry, ok := e.m[strings.ToLower(name)]
	return entry.value, ok
}

func (e *envSet) set(name, value string) {
	key := strings.ToLower(name)
	if old, ok := e.m[key]; ok {
		old.value = value
		e.m[key] = old
		return
	}
	e.m[key] = envEntry{name: name, value: value}
}

func (e *envSet) remove(name string) {
	delete(e.m, strings.ToLower(name))
}

func (e *envSet) sorted() []envEntry {
	out := make([]envEntry, 0, len(e.m))
	for _, entry := range e.m {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i].name)
		lj := strings.ToLower(out[j].name)
		if li != lj {
			return li < lj
		}
		return out[i].name < out[j].name
	})
	return out
}

func (e *envSet) visible() []envEntry {
	all := e.sorted()
	out := all[:0]
	for _, entry := range all {
		if !strings.HasPrefix(entry.name, "=") {
			out = append(out, entry)
		}
	}
	return out
}

func (e *envSet) slice() []string {
	entries := e.sorted()
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.name+"="+entry.value)
	}
	return out
}

// NormalizeEnv collapses case-insensitive duplicate names, keeps the last
// value for each, and returns a sorted NAME=VALUE slice.
func NormalizeEnv(env []string) []string {
	return newEnvSet(env).slice()
}

func (e *envSet) changes(base *envSet) (changed, unset []string) {
	for key, old := range base.m {
		if isMXCOwnedValue(key) {
			continue
		}
		cur, ok := e.m[key]
		if !ok {
			unset = append(unset, old.name)
			continue
		}
		if cur.value != old.value {
			changed = append(changed, cur.name+"="+cur.value)
		}
	}
	for key, cur := range e.m {
		if isMXCOwnedValue(key) {
			continue
		}
		if _, ok := base.m[key]; !ok {
			changed = append(changed, cur.name+"="+cur.value)
		}
	}
	sort.Slice(changed, func(i, j int) bool { return strings.ToLower(changed[i]) < strings.ToLower(changed[j]) })
	sort.Slice(unset, func(i, j int) bool { return strings.ToLower(unset[i]) < strings.ToLower(unset[j]) })
	return changed, unset
}
