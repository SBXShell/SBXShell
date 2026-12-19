package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mandatoryLabelAceType is SYSTEM_MANDATORY_LABEL_ACE_TYPE: the SACL ACE that
// carries an object's integrity label.
const mandatoryLabelAceType = 0x11

// Target is one resolved -path/config path.
type Target struct {
	Path  string
	IsDir bool
}

// Kind names the target type for logs.
func (t Target) Kind() string {
	if t.IsDir {
		return "dir"
	}
	return "file"
}

// labelSDDL builds the SDDL for a mandatory label ACE. NW is no-write-up, the
// default policy for a sandboxed object; directories inherit the label so new
// children are writable too.
func labelSDDL(level Integrity, dir bool) string {
	inherit := ""
	if dir {
		inherit = "OICI"
	}
	return fmt.Sprintf("S:(ML;%s;NW;;;%s)", inherit, level.sid())
}

// labelInfo is the integrity label found on an object.
type labelInfo struct {
	SID   string
	Flags uint8
}

const (
	objectInheritAce    = 0x01
	containerInheritAce = 0x02
	inheritedAce        = 0x10
)

// labelFromSD extracts the mandatory label ACE from a security descriptor. An
// empty SID means the object carries no label. A descriptor without a SACL is
// normal (most objects have none) and reads as unlabeled rather than as an
// error.
func labelFromSD(sd *windows.SECURITY_DESCRIPTOR) (labelInfo, error) {
	if sd == nil {
		return labelInfo{}, nil
	}
	control, _, err := sd.Control()
	if err != nil {
		return labelInfo{}, fmt.Errorf("security descriptor control: %w", err)
	}
	if control&windows.SE_SACL_PRESENT == 0 {
		return labelInfo{}, nil
	}
	sacl, _, err := sd.SACL()
	if err != nil || sacl == nil {
		return labelInfo{}, nil
	}
	for i := uint32(0); i < uint32(sacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(sacl, i, &ace); err != nil {
			return labelInfo{}, fmt.Errorf("GetAce(%d): %w", i, err)
		}
		if ace.Header.AceType != mandatoryLabelAceType {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		return labelInfo{SID: sid.String(), Flags: ace.Header.AceFlags}, nil
	}
	return labelInfo{}, nil
}

// readLabel returns the integrity label set on path.
func readLabel(path string) (labelInfo, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return labelInfo{}, fmt.Errorf("GetNamedSecurityInfo(%s): %w", path, err)
	}
	return labelFromSD(sd)
}

// labelSatisfied reports whether an object already carries the wanted label,
// with inheritance when it is a directory.
func labelSatisfied(sd *windows.SECURITY_DESCRIPTOR, level Integrity, isDir bool) (bool, error) {
	info, err := labelFromSD(sd)
	if err != nil {
		return false, err
	}
	return labelInfoMatches(info, level, isDir), nil
}

// labelInfoMatches applies the same rule as labelSatisfied to a label already
// read back from an object. Directories need OI|CI: the root label is what
// carries the level to the existing and future children.
func labelInfoMatches(info labelInfo, level Integrity, isDir bool) bool {
	if info.SID != level.sid() {
		return false
	}
	if !isDir {
		return true
	}
	return info.Flags&(objectInheritAce|containerInheritAce) == objectInheritAce|containerInheritAce
}

// labelSACL builds the SACL that carries a label ACE. The returned descriptor
// owns the ACL memory, so the caller must keep it alive across the write.
func labelSACL(level Integrity, dir bool) (*windows.SECURITY_DESCRIPTOR, *windows.ACL, error) {
	sd, err := windows.SecurityDescriptorFromString(labelSDDL(level, dir))
	if err != nil {
		return nil, nil, fmt.Errorf("build label descriptor: %w", err)
	}
	sacl, _, err := sd.SACL()
	if err != nil {
		return nil, nil, fmt.Errorf("extract label SACL: %w", err)
	}
	return sd, sacl, nil
}

// applyObjectLabel sets one object's label and nothing else.
func applyObjectLabel(path string, isDir bool, level Integrity) error {
	_, err := applyObjectEdit(objectEdit{Path: path, IsDir: isDir, Label: level})
	return err
}

// controlHint explains the usual reason a label or ACL write is denied.
func controlHint(err error) string {
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return ""
	}
	if processRunsBelowMedium() {
		return " (no-write-up: this process itself runs at low integrity, because the sbxshell.exe image is low-labeled; run the binary from a folder that is not low-labeled)"
	}
	return " (changing a label or DACL needs write-owner/full control of the path: the caller must own it)"
}

// processIntegrity returns the integrity SID of this process's own token.
func processIntegrity() string {
	sid, err := tokenIntegrity(windows.GetCurrentProcessToken())
	if err != nil {
		return ""
	}
	return sid
}

// processRunsBelowMedium reports whether Windows runs this process below medium
// integrity.
//
// This matters for a surprising reason: the loader applies the integrity label
// of the executable image to the process token. An sbxshell.exe that sits in a
// low-labeled folder therefore runs at low integrity itself, and no-write-up
// then blocks relabeling medium objects (and even creating a directory in the
// user's %TEMP%). Shipping the binary into an unlabeled folder avoids it.
func processRunsBelowMedium() bool {
	switch processIntegrity() {
	case "S-1-16-0", "S-1-16-4096":
		return true
	}
	return false
}

// provisioner applies the requested label and, when capabilities are in use,
// the write allowlist for each target.
type provisioner struct {
	// level is the integrity label to install on objects.
	level Integrity
	// revoke removes the write allowlist instead of installing it (-label
	// medium undoes a sandbox run).
	revoke bool
	// caps is nil when no capability identity is involved (label-only runs).
	caps *capabilitySet
	// recursive forces the root security descriptor to be rewritten so Windows
	// re-runs automatic inheritance over the existing tree. It does not make
	// sbxshell walk the children.
	recursive bool
	logf      func(string, ...any)

	changed   int
	satisfied int
	sids      []string
}

func newProvisioner(cfg *Config, caps *capabilitySet, logf func(string, ...any)) *provisioner {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &provisioner{
		level:     cfg.LabelLevel(),
		revoke:    cfg.LabelLevel() == IntegrityMedium && caps != nil,
		caps:      caps,
		recursive: cfg.Recursive,
		logf:      logf,
	}
}

// editFor builds the desired end state of one object.
func (p *provisioner) editFor(t Target) (objectEdit, error) {
	edit := objectEdit{Path: t.Path, IsDir: t.IsDir, Label: p.level}
	if p.caps == nil {
		return edit, nil
	}
	canonical, err := canonicalPath(t.Path)
	if err != nil {
		return edit, err
	}
	if p.revoke {
		sddl, ok := p.caps.cache.lookup(canonical)
		if !ok {
			// Derivation is deterministic, so the identity is still known even
			// when the cache entry is gone.
			sddl = deriveCapabilitySID(workspaceSIDSalt, canonical)
		}
		sid, err := windows.StringToSid(sddl)
		if err != nil {
			return edit, fmt.Errorf("capability SID %s: %w", sddl, err)
		}
		edit.Revoke = sid
		return edit, nil
	}
	sid, sddl, err := p.caps.sid(t.Path)
	if err != nil {
		return edit, err
	}
	edit.Grant = sid
	p.sids = append(p.sids, fmt.Sprintf("%s -> %s", canonical, sddl))
	return edit, nil
}

// apply provisions one object.
func (p *provisioner) apply(t Target) (editResult, error) {
	edit, err := p.editFor(t)
	if err != nil {
		return editResult{}, err
	}
	return applyObjectEdit(edit)
}

// provisionAll provisions every target. Grants are written at the root only:
// Windows automatically propagates inheritable ACEs and labels to the existing
// children. Only an undo (-label medium) still walks, because trees provisioned
// by older versions carry explicit non-inherited copies that a root-only change
// cannot remove.
func (p *provisioner) provisionAll(targets []Target) error {
	for _, t := range targets {
		edit, err := p.editFor(t)
		if err != nil {
			return err
		}
		if p.recursive && t.IsDir {
			// -recursive is a repair knob now: rewrite the root so Windows
			// re-imposes inheritance on the existing tree.
			edit.Force = true
		}
		res, err := applyObjectEdit(edit)
		if err != nil {
			return err
		}
		p.count(res)
		if !t.IsDir || p.level != IntegrityMedium {
			continue
		}
		// Undo path only. The root change already removes the inherited copies;
		// this sweep removes the explicit legacy copies (and any inherited
		// copy left by a partial or blocked propagation), and converges a tree
		// whose root already looked clean.
		if err := p.walkChildren(t, edit); err != nil {
			return err
		}
	}
	return nil
}

// count tallies one applied edit.
func (p *provisioner) count(res editResult) {
	if res.Satisfied {
		p.satisfied++
		return
	}
	p.changed++
}

// walkChildren applies the root's undo edit to its existing children. Grants do
// not use this any more: the inheritable root ACE and label reach existing
// children through Windows' automatic propagation. Undo still needs the sweep
// because older sbxshell versions stored explicit, non-inherited copies of the
// root ACE and label on those children; removing the root's ACE does not remove
// them. Reusing the root's SID here keeps the cleanup targeted at exactly the
// grant recorded for this path.
func (p *provisioner) walkChildren(root Target, rootEdit objectEdit) error {
	return filepath.WalkDir(root.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root.Path {
			return nil
		}
		if !d.Type().IsRegular() && !d.IsDir() {
			return nil // skip devices, symlinks and other reparse points
		}
		child := rootEdit
		child.Path = path
		child.IsDir = d.IsDir()
		// -recursive forces only the root rewrite. A forced child would re-run
		// propagation from every node of the tree, which is exactly the cost
		// this change removes.
		child.Force = false
		res, err := applyObjectEdit(child)
		if err != nil {
			return err
		}
		p.count(res)
		return nil
	})
}

// summary describes what provisioning did, for the run summary.
func (p *provisioner) summary() string {
	if p.changed == 0 && p.satisfied > 0 {
		return fmt.Sprintf("already labeled %s (%d object(s))", p.level, p.satisfied)
	}
	if p.satisfied > 0 {
		return fmt.Sprintf("relabeled %s via native API (%d object(s), %d already compliant)", p.level, p.changed, p.satisfied)
	}
	return fmt.Sprintf("relabeled %s via native API (%d object(s))", p.level, p.changed)
}

// tempWorkspace is the private scratch directory a sandboxed child gets.
type tempWorkspace struct {
	Dir       string
	SID       *windows.SID
	SIDString string
	generated bool
}

// dir is nil-safe so callers can use the workspace without branching.
func (w *tempWorkspace) dir() string {
	if w == nil {
		return ""
	}
	return w.Dir
}

// cleanup revokes the temp allowlist and removes a generated directory. It is
// best-effort: failures after the child exits must not mask its exit code.
func (w *tempWorkspace) cleanup() {
	if w == nil || w.Dir == "" {
		return
	}
	if w.SID != nil {
		if _, err := applyObjectEdit(objectEdit{
			Path: w.Dir, IsDir: true, Revoke: w.SID, Label: tempRestoreLabel(processRunsBelowMedium()),
		}); err != nil {
			// A leftover Low directory with a capability ACE is harmless once the
			// SID is no longer minted; report it and keep going.
			fmt.Fprintf(os.Stderr, "sbxshell: warning: revoking temp allowlist on %s: %v\n", w.Dir, err)
		}
	}
	if w.generated {
		if err := os.RemoveAll(w.Dir); err != nil {
			fmt.Fprintf(os.Stderr, "sbxshell: warning: removing temp dir %s: %v\n", w.Dir, err)
		}
	}
}

// newTempWorkspace creates the private temp directory without provisioning it.
// Provisioning happens after the token exists, so a bad token never leaves a
// labeled directory behind; the creation itself is undone by cleanup.
func newTempWorkspace(cfg *Config) (*tempWorkspace, error) {
	if !cfg.tempEnabled() {
		return nil, nil
	}
	ws := &tempWorkspace{}
	below := processRunsBelowMedium()
	if cfg.Temp.Dir != "" {
		if err := os.MkdirAll(cfg.Temp.Dir, 0o755); err != nil {
			return nil, fmt.Errorf("create temp dir %s: %w%s", cfg.Temp.Dir, err, controlHint(err))
		}
		ws.Dir = cfg.Temp.Dir
		return ws, nil
	}
	var failures []string
	for _, base := range tempDirCandidates(below) {
		dir, err := os.MkdirTemp(base, "sbxshell-")
		if err == nil {
			ws.Dir = dir
			ws.generated = true
			return ws, nil
		}
		failures = append(failures, fmt.Sprintf("%s: %v", base, err))
	}
	return nil, fmt.Errorf("create temp dir: %s%s", strings.Join(failures, "; "), tempDirHint(below))
}

// tempDirCandidates lists the base directories to try, in order, for the
// generated private temp directory.
//
// %TEMP% is the normal answer; %LOCALAPPDATA%\Temp is its frequent twin and the
// dedupe skips it when both name the same path. The executable's own directory is
// the fallback that matters when this process runs at Low integrity: the loader
// copied the image's label onto the process, no-write-up then refuses to create
// anything inside a Medium-integrity %TEMP%, and the folder the binary sits in is
// at least a Low location, so a Low process may still be able to write there.
func tempDirCandidates(belowMedium bool) []string {
	seen := make(map[string]bool, 4)
	out := make([]string, 0, 3)
	add := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		key := strings.ToLower(p)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	add(os.TempDir())
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		add(filepath.Join(local, "Temp"))
	}
	if belowMedium {
		if exe, err := os.Executable(); err == nil {
			add(filepath.Dir(exe))
		}
	}
	return out
}

// tempDirHint says what to do when every candidate base directory was refused.
func tempDirHint(belowMedium bool) string {
	if belowMedium {
		return " (this process runs at low integrity because the sbxshell.exe image is low-labeled, so no-write-up blocks creating a folder in any medium-integrity directory; pass -temp with a folder it can write, or run sbxshell.exe from a folder that is not low-labeled)"
	}
	return " (pass -temp <dir> to choose another location)"
}

// tempRestoreLabel is the label cleanup leaves on the temp directory. Raising a
// label to Medium is already impossible for a Low process (no-write-up), so such
// a process restores its own level instead of failing a best-effort cleanup with
// a confusing error. A generated directory is deleted right afterwards anyway;
// an explicit -temp directory is what this actually keeps tidy.
func tempRestoreLabel(belowMedium bool) Integrity {
	if belowMedium {
		return IntegrityLow
	}
	return IntegrityMedium
}

// capabilitySIDs derives the temp directory's own write identity so the token
// can carry it as a restricting SID. Temp identity is deliberately separate from
// the workspace identity: two live sandboxes must not be able to write each
// other's scratch space.
func (w *tempWorkspace) capabilitySIDs(cfg *Config, caps *capabilitySet) ([]*windows.SID, error) {
	if w == nil || caps == nil || !cfg.writeRestricted() {
		return nil, nil
	}
	sid, sddl, err := tempSID(w.Dir)
	if err != nil {
		return nil, err
	}
	w.SID = sid
	w.SIDString = sddl
	return []*windows.SID{sid}, nil
}

// provision labels the directory to the child's own level (never the -label
// level: the child has to be able to write here) and grants its identity.
func (w *tempWorkspace) provision(cfg *Config) error {
	if w == nil {
		return nil
	}
	edit := objectEdit{Path: w.Dir, IsDir: true}
	if cfg.Level().touchesToken() {
		edit.Label = cfg.Level()
	}
	edit.Grant = w.SID
	if edit.Label == IntegrityNone && edit.Grant == nil {
		return nil
	}
	_, err := applyObjectEdit(edit)
	return err
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
